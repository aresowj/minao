package ci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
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

const (
	hooksBackupDirName    = "original-git-hooks"
	maxPreservedHookBytes = 4 << 20
)

func quarantineWorkspaceHooksDir(workspaceDir string) error {
	hooksDir := filepath.Join(workspaceDir, ".git", "hooks")
	info, err := os.Lstat(hooksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return os.RemoveAll(hooksDir)
	}
	quarantine := filepath.Join(workspaceDir, ".git", fmt.Sprintf("hooks.minao-quarantine-%d", time.Now().UnixNano()))
	if err := os.Rename(hooksDir, quarantine); err != nil {
		return sanitizeWorkspaceHooksDir(workspaceDir)
	}
	return nil
}

func captureWorkspaceGitHooks(workspaceDir, backupDir string) ([]HookEntry, error) {
	hooksDir := filepath.Join(workspaceDir, ".git", "hooks")
	info, err := os.Lstat(hooksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect workspace git hooks: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("workspace git hooks path is not a trusted directory")
	}
	if err := os.RemoveAll(backupDir); err != nil {
		return nil, fmt.Errorf("clear hook backup: %w", err)
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return nil, fmt.Errorf("create hook backup: %w", err)
	}
	entries := make([]HookEntry, 0)
	totalBytes := int64(0)
	walkErr := filepath.WalkDir(hooksDir, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == hooksDir {
			return nil
		}
		rel, err := filepath.Rel(hooksDir, current)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		backupPath := filepath.Join(backupDir, rel)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(current)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o700); err != nil {
				return err
			}
			if err := os.Symlink(target, backupPath); err != nil && !os.IsExist(err) {
				return err
			}
			entries = append(entries, HookEntry{Path: relSlash, Kind: "symlink", Target: target})
		case info.IsDir():
			if err := os.MkdirAll(backupPath, 0o700); err != nil {
				return err
			}
			entries = append(entries, HookEntry{Path: relSlash, Kind: "dir", Mode: uint32(info.Mode().Perm())})
		case info.Mode().IsRegular():
			totalBytes += info.Size()
			if totalBytes > maxPreservedHookBytes {
				return errors.New("workspace git hooks exceed the preservation size limit")
			}
			data, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			if err := os.MkdirAll(filepath.Dir(backupPath), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(backupPath, data, 0o600); err != nil {
				return err
			}
			entries = append(entries, HookEntry{
				Path: relSlash, Kind: "file", Mode: uint32(info.Mode().Perm()), SHA256: hex.EncodeToString(sum[:]),
			})
		default:
			return fmt.Errorf("unsupported workspace hook entry %q", relSlash)
		}
		return nil
	})
	if walkErr != nil {
		_ = os.RemoveAll(backupDir)
		return nil, walkErr
	}
	return entries, nil
}

func readPreservedHook(backupPath string) ([]byte, error) {
	info, err := os.Lstat(backupPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("hook backup is not a regular file")
	}
	if info.Size() < 0 || info.Size() > maxPreservedHookBytes {
		return nil, errors.New("hook backup exceeds the size limit")
	}
	file, err := os.Open(backupPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !after.Mode().IsRegular() || !os.SameFile(info, after) {
		return nil, errors.New("hook backup changed while reading")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxPreservedHookBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxPreservedHookBytes {
		return nil, errors.New("hook backup exceeds the size limit")
	}
	return data, nil
}

func verifyPreservedHooks(backupDir string, entries []HookEntry) error {
	for _, entry := range entries {
		clean, err := normalizeTrackedHooksPath(entry.Path)
		if err != nil || clean != entry.Path {
			return fmt.Errorf("unsafe preserved hook path %q", entry.Path)
		}
		backupPath := filepath.Join(backupDir, filepath.FromSlash(entry.Path))
		info, err := os.Lstat(backupPath)
		if err != nil {
			return fmt.Errorf("preserved hook %q is unavailable: %w", entry.Path, err)
		}
		switch entry.Kind {
		case "dir":
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("preserved hook directory %q was modified", entry.Path)
			}
		case "symlink":
			if info.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("preserved hook symlink %q was modified", entry.Path)
			}
			target, err := os.Readlink(backupPath)
			if err != nil || target != entry.Target {
				return fmt.Errorf("preserved hook symlink %q was modified", entry.Path)
			}
		case "file":
			data, err := readPreservedHook(backupPath)
			if err != nil {
				return fmt.Errorf("preserved hook file %q is unreadable: %w", entry.Path, err)
			}
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) != entry.SHA256 {
				return fmt.Errorf("preserved hook file %q was modified", entry.Path)
			}
		default:
			return fmt.Errorf("invalid preserved hook kind %q", entry.Kind)
		}
	}
	return nil
}

func removeHooksTree(root string) error {
	if info, err := os.Lstat(root); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(root, info.Mode().Perm()|0o700)
	}
	_ = filepath.WalkDir(root, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry == nil {
			return nil
		}
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			if info, err := entry.Info(); err == nil {
				_ = os.Chmod(current, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
	return os.RemoveAll(root)
}

func restoreWorkspaceGitHooks(workspaceDir, stateDir string, hooks HooksState) error {
	if !hooks.Preserved {
		return sanitizeWorkspaceHooksDir(workspaceDir)
	}
	backupDir := filepath.Join(stateDir, hooksBackupDirName)
	fail := func(err error) error {
		_ = quarantineWorkspaceHooksDir(workspaceDir)
		return err
	}
	if err := verifyPreservedHooks(backupDir, hooks.GitHooks); err != nil {
		return fail(err)
	}
	gitDir := filepath.Join(workspaceDir, ".git")
	stagingDir := filepath.Join(gitDir, fmt.Sprintf("hooks.minao-restore-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return fail(fmt.Errorf("create hook restoration staging directory: %w", err))
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = removeHooksTree(stagingDir)
		}
	}()
	// Create directories writable first, write all children, then apply the
	// captured directory modes from the deepest entries upward.
	for _, entry := range hooks.GitHooks {
		if entry.Kind == "dir" {
			if err := os.MkdirAll(filepath.Join(stagingDir, filepath.FromSlash(entry.Path)), 0o700); err != nil {
				return fail(err)
			}
		}
	}
	for _, entry := range hooks.GitHooks {
		dst := filepath.Join(stagingDir, filepath.FromSlash(entry.Path))
		backupPath := filepath.Join(backupDir, filepath.FromSlash(entry.Path))
		switch entry.Kind {
		case "dir":
			continue
		case "symlink":
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return fail(err)
			}
			if err := os.Symlink(entry.Target, dst); err != nil {
				return fail(err)
			}
		case "file":
			data, err := readPreservedHook(backupPath)
			if err != nil {
				return fail(err)
			}
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) != entry.SHA256 {
				return fail(fmt.Errorf("preserved hook file %q changed during restoration", entry.Path))
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return fail(err)
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return fail(err)
			}
			if entry.Mode != 0 {
				if err := os.Chmod(dst, os.FileMode(entry.Mode)); err != nil {
					return fail(err)
				}
			}
		}
	}
	for i := len(hooks.GitHooks) - 1; i >= 0; i-- {
		entry := hooks.GitHooks[i]
		if entry.Kind != "dir" || entry.Mode == 0 {
			continue
		}
		dst := filepath.Join(stagingDir, filepath.FromSlash(entry.Path))
		if err := os.Chmod(dst, os.FileMode(entry.Mode)); err != nil {
			return fail(err)
		}
	}
	hooksDir := filepath.Join(gitDir, "hooks")
	oldDir := filepath.Join(gitDir, fmt.Sprintf("hooks.minao-old-%d", time.Now().UnixNano()))
	hadOld := false
	if _, err := os.Lstat(hooksDir); err == nil {
		if err := os.Rename(hooksDir, oldDir); err != nil {
			return fail(fmt.Errorf("move existing hooks directory aside: %w", err))
		}
		hadOld = true
	} else if !os.IsNotExist(err) {
		return fail(err)
	}
	if err := os.Rename(stagingDir, hooksDir); err != nil {
		if hadOld {
			_ = os.Rename(oldDir, hooksDir)
		}
		return fail(fmt.Errorf("activate restored hooks directory: %w", err))
	}
	cleanupStaging = false
	if hadOld {
		_ = removeHooksTree(oldDir)
	}
	return nil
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

func isSafeCoreActionConfigKey(lowerKey string) bool {
	switch lowerKey {
	case "core.repositoryformatversion",
		"core.filemode",
		"core.logallrefupdates",
		"core.ignorecase",
		"core.precomposeunicode",
		"core.autocrlf",
		"core.safecrlf",
		"core.eol",
		"core.symlinks",
		"core.longpaths",
		"core.fscache",
		"core.protectntfs",
		"core.protecthfs",
		"core.quotepath",
		"core.sparsecheckout",
		"core.sparsecheckoutcone",
		"core.splitindex",
		"core.untrackedcache",
		"core.commitgraph",
		"core.multipackindex",
		"core.preloadindex",
		"core.hidedotfiles",
		"core.checkstat",
		"core.trustctime",
		"core.abbrev":
		return true
	default:
		return false
	}
}

func isSafeOriginActionConfigKey(lowerKey string) bool {
	switch lowerKey {
	case "remote.origin.promisor",
		"remote.origin.partialclonefilter",
		"remote.origin.tagopt",
		"remote.origin.prune",
		"remote.origin.prunetags",
		"remote.origin.followremotetag",
		"remote.origin.skipfetchall":
		return true
	default:
		return false
	}
}

func isSafePushDefault(value string) bool {
	switch value {
	case "nothing", "current", "upstream", "tracking", "simple", "matching":
		return true
	default:
		return false
	}
}

func isSafeActionConfigSectionKey(lowerKey string) bool {
	for _, prefix := range []string{
		"extensions.",
		"gc.",
		"index.",
		"pack.",
		"fetch.",
		"checkout.",
		"feature.",
		"advice.",
	} {
		if strings.HasPrefix(lowerKey, prefix) && len(lowerKey) > len(prefix) {
			return true
		}
	}
	return lowerKey == "init.defaultbranch" || lowerKey == "safe.directory"
}

func isSafeHTTPExtraHeaderKey(lowerKey string) bool {
	if !strings.HasPrefix(lowerKey, "http.") || !strings.HasSuffix(lowerKey, ".extraheader") {
		return false
	}
	urlPart := lowerKey[len("http.") : len(lowerKey)-len(".extraheader")]
	return strings.HasPrefix(urlPart, "https://") || strings.HasPrefix(urlPart, "http://")
}

func (r *Runner) validateActionWorkspaceConfig(ctx context.Context, workspaceDir, expectedHooksPath, expectedOriginURL, expectedOriginFetch string, expectedOriginFetches []string, autoFix bool) error {
	configPath := filepath.Join(workspaceDir, ".git", "config")
	if err := r.validateActionGitConfigFile(ctx, workspaceDir, configPath, true, expectedHooksPath, expectedOriginURL, expectedOriginFetch, expectedOriginFetches, autoFix); err != nil {
		return err
	}
	worktreeConfigPath := filepath.Join(workspaceDir, ".git", "config.worktree")
	if _, err := os.Lstat(worktreeConfigPath); err == nil {
		if err := r.validateActionGitConfigFile(ctx, workspaceDir, worktreeConfigPath, false, expectedHooksPath, expectedOriginURL, expectedOriginFetch, expectedOriginFetches, autoFix); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect action workspace worktree git config: %w", err)
	}
	return nil
}

func (r *Runner) validateActionGitConfigFile(ctx context.Context, workspaceDir, configPath string, requireMainKeys bool, expectedHooksPath, expectedOriginURL, expectedOriginFetch string, expectedOriginFetches []string, autoFix bool) error {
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
	var originFetches []string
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
		case isSafeCoreActionConfigKey(lowerKey):
			// Standard repository format and checkout keys.
		case lowerKey == "core.bare":
			if !ok || !strings.EqualFold(strings.TrimSpace(value), "false") {
				return fmt.Errorf("unexpected local git configuration value for %s", key)
			}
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
			if autoFix {
				if value != "current" {
					return errors.New("action workspace git config modified push.default")
				}
			} else if !isSafePushDefault(value) {
				return errors.New("action workspace git config modified push.default")
			}
		case lowerKey == "remote.origin.url":
			originURL = value
			originURLCount++
		case lowerKey == "remote.origin.fetch":
			originFetches = append(originFetches, value)
		case isSafeOriginActionConfigKey(lowerKey):
			// Safe partial-clone / fetch settings on origin.
		case isSafeHTTPExtraHeaderKey(lowerKey):
			if len(value) > 16384 {
				return fmt.Errorf("unexpected local git configuration value for %s", key)
			}
		case isSafeActionConfigSectionKey(lowerKey):
			// Safe non-executable repository settings (extensions, gc, index, pack, fetch, etc.).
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
	if !requireMainKeys {
		if originURLCount > 0 || len(originFetches) > 0 {
			return errors.New("action workspace worktree config modified origin remote")
		}
		return nil
	}
	if !foundHooksPath || hooksPath != expectedHooksPath {
		return errors.New("action workspace git hook isolation is not active")
	}
	if originURLCount > 1 {
		return errors.New("action workspace git config modified remote.origin.url")
	}
	if strings.TrimSpace(expectedOriginURL) != "" {
		if originURLCount != 1 || sanitizeOriginURL(originURL) != expectedOriginURL {
			return errors.New("action workspace git config modified remote.origin.url")
		}
	} else if originURLCount == 1 && sanitizeOriginURL(originURL) == "" {
		return errors.New("action workspace git config modified remote.origin.url")
	}
	switch {
	case len(expectedOriginFetches) > 0:
		if !slices.Equal(originFetches, expectedOriginFetches) {
			return errors.New("action workspace git config modified remote.origin.fetch")
		}
	case strings.TrimSpace(expectedOriginFetch) != "":
		if len(originFetches) == 0 || !slices.Contains(originFetches, expectedOriginFetch) {
			return errors.New("action workspace git config modified remote.origin.fetch")
		}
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

// rejectSymlinkAncestors rejects existing symlink or non-directory ancestors
// beneath root for a relative path so restoration can never traverse a model
// planted symlink outside the workspace.
func rejectSymlinkAncestors(root, rel string) error {
	parts := strings.Split(strings.Trim(rel, "/"), "/")
	if len(parts) == 0 {
		return errors.New("hook path is empty")
	}
	current := root
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("unsafe hook path component %q", part)
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("inspect hook path ancestor %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("hook path ancestor %q is not a trusted directory", current)
		}
	}
	return nil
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
	if err := rejectSymlinkAncestors(workspaceDir, clean); err != nil {
		return "", err
	}
	target := filepath.Join(workspaceDir, filepath.FromSlash(clean))
	if err := os.RemoveAll(target); err != nil {
		return "", fmt.Errorf("clear hook directory %q: %w", clean, err)
	}
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", fmt.Errorf("recreate hook directory %q: %w", clean, err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(workspaceDir)
	if err != nil {
		return "", fmt.Errorf("resolve workspace for hook restore: %w", err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", fmt.Errorf("resolve hook target: %w", err)
	}
	if rel, err := filepath.Rel(resolvedRoot, resolvedTarget); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("hook target %q escapes the workspace", clean)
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
		if err := rejectSymlinkAncestors(workspaceDir, relClean); err != nil {
			return "", err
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

func (r *Runner) validateActionWorkspace(ctx context.Context, stateDir string, state *PhaseState) error {
	expectedHooks := filepath.Join(stateDir, "empty-hooks")
	if err := verifyEmptyHooksDir(expectedHooks); err != nil {
		return fmt.Errorf("action workspace git hook isolation was modified: %w", err)
	}
	if err := r.validateActionWorkspaceConfig(ctx, state.Workspace, expectedHooks, state.OriginURL, state.OriginFetch, state.OriginFetches, state.AutoFix); err != nil {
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
