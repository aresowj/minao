package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

const (
	defaultCommandTimeout = 15 * time.Minute
	cleanupTimeout        = 10 * time.Second
)

type commandSpec struct {
	gitPath string
	env     []string
	timeout time.Duration
	runner  runtime.Runner
}

func (c commandSpec) run(ctx context.Context, dir, name string, args ...string) (runtime.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := c.runner
	timeout := c.timeout
	if timeout == 0 {
		timeout = runner.DefaultTimeout
		if timeout == 0 {
			timeout = defaultCommandTimeout
		}
	}
	return runner.Run(ctx, runtime.Command{
		Path:    name,
		Args:    append([]string(nil), args...),
		Dir:     dir,
		Env:     c.env,
		Timeout: timeout,
	})
}

func (c commandSpec) git(ctx context.Context, dir string, args ...string) (runtime.Result, error) {
	path := c.gitPath
	if strings.TrimSpace(path) == "" {
		path = "git"
	}
	return c.run(ctx, dir, path, args...)
}

func (c commandSpec) gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	result, err := c.git(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}

func readScopedGitConfig(dir string) ([]byte, error) {
	configPath := filepath.Join(dir, ".git", "config")
	info, err := os.Lstat(configPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("git config is not a regular file")
	}
	if info.Size() > 1<<20 {
		return nil, errors.New("git config exceeds the size limit")
	}
	return os.ReadFile(configPath)
}

// gitAuthEnvironment returns a copy of env with a transient GitHub HTTP
// extraheader for the guarded fetch/push path. The token is never persisted in
// repository or global git config, so the untrusted review checkout cannot read
// it from .git/config.
func gitAuthEnvironment(env []string, token string) []string {
	token = strings.TrimSpace(token)
	if token == "" {
		return append([]string(nil), env...)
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

func wrapContextError(op string, ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return review.WrapError(review.ClassTimeout, op, context.DeadlineExceeded)
	case errors.Is(ctx.Err(), context.Canceled):
		return review.WrapError(review.ClassCanceled, op, context.Canceled)
	default:
		return nil
	}
}

func fallbackContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx != nil && ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.Background(), timeout)
}

func commandFailure(name string, result runtime.Result, err error) error {
	if err == nil {
		return nil
	}
	detail := strings.TrimSpace(string(result.Stderr))
	detail = runtime.NewRedactor().Redact(detail)
	if len(detail) > 400 {
		detail = detail[:400]
	}
	if detail == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w: %s", name, err, detail)
}

func buildIsolatedEnv(root *runtime.TempRoot, provided, source []string) ([]string, error) {
	if provided != nil {
		return append([]string(nil), provided...), nil
	}
	home, err := root.Dir("home")
	if err != nil {
		return nil, err
	}
	if _, err := root.Dir("home/.config"); err != nil {
		return nil, err
	}
	if _, err := root.Dir("home/.local/share"); err != nil {
		return nil, err
	}
	if _, err := root.Dir("home/.local/state"); err != nil {
		return nil, err
	}
	if _, err := root.Dir("home/.cache"); err != nil {
		return nil, err
	}
	gitConfig, err := root.WriteFile("gitconfig", nil, 0o600)
	if err != nil {
		return nil, err
	}
	tmpDir, err := root.Dir("tmp")
	if err != nil {
		return nil, err
	}
	if source == nil {
		source = os.Environ()
	}
	env := runtime.BaseEnvironment(source)
	env = append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME="+filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"GIT_CONFIG_GLOBAL="+gitConfig,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"TMPDIR="+tmpDir,
		"TEMP="+tmpDir,
		"TMP="+tmpDir,
	)
	return env, nil
}

// HookIsolation captures a repository's prior core.hooksPath, points git at an
// empty private hooks directory, and restores the prior value on Restore.
type HookIsolation struct {
	mu       sync.Mutex
	repoDir  string
	hooksDir string
	ownsDir  bool
	prior    string
	hadPrior bool
	captured bool
	active   bool
	cmd      commandSpec
}

// HookIsolationOptions configures HookIsolation.
type HookIsolationOptions struct {
	RepoDir    string
	HooksDir   string
	TempParent string
	GitPath    string
	Env        []string
	Timeout    time.Duration
	Runner     runtime.Runner
}

// IsolateHooks points RepoDir's local core.hooksPath at an empty directory.
// The pre-existing value is captured even when it is unset so Restore can put
// the repository back exactly as it was found.
func IsolateHooks(ctx context.Context, opts HookIsolationOptions) (*HookIsolation, error) {
	const op = "IsolateHooks"
	if strings.TrimSpace(opts.RepoDir) == "" {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("repository directory is required"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := wrapContextError(op, ctx); err != nil {
		return nil, err
	}
	hooksDir := opts.HooksDir
	ownsDir := false
	if hooksDir == "" {
		dir, err := os.MkdirTemp(opts.TempParent, "minao-hooks-")
		if err != nil {
			return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("create empty hooks dir: %w", err))
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("secure empty hooks dir: %w", err))
		}
		hooksDir = dir
		ownsDir = true
	} else {
		if err := os.MkdirAll(hooksDir, 0o700); err != nil {
			return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("prepare empty hooks dir: %w", err))
		}
		info, err := os.Stat(hooksDir)
		if err != nil || !info.IsDir() {
			return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("hooks path %q is not a directory", hooksDir))
		}
	}
	cleanupDir := func() {
		if ownsDir {
			_ = os.RemoveAll(hooksDir)
		}
	}
	cmd := commandSpec{
		gitPath: opts.GitPath,
		env:     append([]string(nil), opts.Env...),
		timeout: opts.Timeout,
		runner:  opts.Runner,
	}
	h := &HookIsolation{repoDir: opts.RepoDir, hooksDir: hooksDir, ownsDir: ownsDir, cmd: cmd}

	priorResult, priorErr := cmd.git(ctx, opts.RepoDir, "config", "--local", "--get", "core.hooksPath")
	if priorErr != nil {
		if err := wrapContextError(op, ctx); err != nil {
			cleanupDir()
			return nil, err
		}
		h.prior = ""
		h.hadPrior = false
	} else {
		prior := strings.TrimSpace(string(priorResult.Stdout))
		h.prior = prior
		h.hadPrior = prior != ""
	}
	h.captured = true

	if _, err := cmd.git(ctx, opts.RepoDir, "config", "--local", "core.hooksPath", hooksDir); err != nil {
		cleanupDir()
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git config core.hooksPath", runtime.Result{}, err))
	}
	h.active = true
	return h, nil
}

// HooksPath returns the empty hooks directory currently configured.
func (h *HookIsolation) HooksPath() string {
	if h == nil {
		return ""
	}
	return h.hooksDir
}

// Prior returns the captured prior hooks path and whether it was set.
func (h *HookIsolation) Prior() (string, bool) {
	if h == nil {
		return "", false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.prior, h.hadPrior
}

// Captured reports whether the prior hooks path was captured.
func (h *HookIsolation) Captured() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.captured
}

// Active reports whether the empty hooks path is still configured.
func (h *HookIsolation) Active() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active
}

// VerifyEmpty verifies that the isolated hooks directory still exists as a
// regular directory and contains no entries. It never invokes git, so it can
// be used to inspect untrusted checkouts before running runner-owned Git
// commands.
func (h *HookIsolation) VerifyEmpty() error {
	if h == nil {
		return errors.New("git hook isolation is not active")
	}
	h.mu.Lock()
	active := h.active
	hooksDir := h.hooksDir
	h.mu.Unlock()
	if !active || hooksDir == "" {
		return errors.New("git hook isolation is not active")
	}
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

// Restore puts the repository's prior core.hooksPath back, even when ctx has
// already been cancelled, and removes any directory created by IsolateHooks.
func (h *HookIsolation) Restore(ctx context.Context) error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.active {
		return nil
	}
	op := "HookIsolation.Restore"
	runCtx, cancel := fallbackContext(ctx, cleanupTimeout)
	defer cancel()

	var restoreErr error
	if h.hadPrior && h.prior != "" {
		_, err := h.cmd.git(runCtx, h.repoDir, "config", "--local", "core.hooksPath", h.prior)
		if err != nil {
			restoreErr = review.WrapError(review.ClassUnavailable, op, commandFailure("git config restore core.hooksPath", runtime.Result{}, err))
		}
	} else {
		_, err := h.cmd.git(runCtx, h.repoDir, "config", "--local", "--unset", "core.hooksPath")
		if err != nil {
			var exitErr *runtime.ExitError
			if !errors.As(err, &exitErr) || (exitErr.ExitCode != 1 && exitErr.ExitCode != 5) {
				restoreErr = review.WrapError(review.ClassUnavailable, op, commandFailure("git config unset core.hooksPath", runtime.Result{}, err))
			}
		}
	}
	h.active = false
	if h.ownsDir {
		if err := os.RemoveAll(h.hooksDir); err != nil && restoreErr == nil {
			restoreErr = review.WrapError(review.ClassInternal, op, fmt.Errorf("remove empty hooks dir: %w", err))
		}
	}
	return restoreErr
}

// Manager owns a set of snapshots and removes all of them on Close.
type Manager struct {
	mu         sync.Mutex
	tempParent string
	snapshots  map[*Snapshot]struct{}
	closed     bool
}

// NewManager creates a workspace lifecycle manager using tempParent for
// snapshot roots when a snapshot does not set its own parent.
func NewManager(tempParent string) *Manager {
	return &Manager{tempParent: tempParent, snapshots: make(map[*Snapshot]struct{})}
}

// NewSnapshot creates a read-only snapshot tracked by the manager.
func (m *Manager) NewSnapshot(ctx context.Context, opts SnapshotOptions) (*Snapshot, error) {
	op := "Manager.NewSnapshot"
	if m == nil {
		return NewSnapshot(ctx, opts)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, review.WrapError(review.ClassUnavailable, op, errors.New("workspace manager is closed"))
	}
	if opts.TempParent == "" {
		opts.TempParent = m.tempParent
	}
	m.mu.Unlock()

	snapshot, err := NewSnapshot(ctx, opts)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = snapshot.Close()
		return nil, review.WrapError(review.ClassUnavailable, op, errors.New("workspace manager is closed"))
	}
	snapshot.manager = m
	m.snapshots[snapshot] = struct{}{}
	m.mu.Unlock()
	return snapshot, nil
}

func (m *Manager) removeSnapshot(snapshot *Snapshot) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.snapshots, snapshot)
	m.mu.Unlock()
}

// Close closes every tracked snapshot. Repeated calls are safe.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	snapshots := make([]*Snapshot, 0, len(m.snapshots))
	for snapshot := range m.snapshots {
		snapshots = append(snapshots, snapshot)
	}
	m.snapshots = make(map[*Snapshot]struct{})
	m.mu.Unlock()

	var errs []error
	for _, snapshot := range snapshots {
		if err := snapshot.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// TrustedTree is a staged trusted checkout isolated under a private directory.
type TrustedTree struct {
	Root     string
	Checkout string
}

// IsolateTrustedTree moves <workspaceDir>/.pr-review-trusted to a new private
// directory under tempParent, leaving the staged copy gone and removing partial
// state if the move fails.
func IsolateTrustedTree(workspaceDir, tempParent string) (*TrustedTree, error) {
	const op = "IsolateTrustedTree"
	if strings.TrimSpace(workspaceDir) == "" {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("workspace directory is required"))
	}
	staged := filepath.Join(workspaceDir, ".pr-review-trusted")
	info, err := os.Lstat(staged)
	if err != nil {
		return nil, review.WrapError(review.ClassUnavailable, op, fmt.Errorf("staged trusted checkout is missing: %w", err))
	}
	if !info.IsDir() {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("staged trusted checkout is not a directory"))
	}
	root, err := os.MkdirTemp(tempParent, "minao-trusted-")
	if err != nil {
		return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("create trusted tree root: %w", err))
	}
	if err := os.Chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return nil, review.WrapError(review.ClassInternal, op, fmt.Errorf("secure trusted tree root: %w", err))
	}
	checkout := filepath.Join(root, "checkout")
	cleanup := func(err error) (*TrustedTree, error) {
		_ = os.RemoveAll(root)
		return nil, err
	}
	if err := os.Rename(staged, checkout); err != nil {
		if copyErr := copyDirTree(staged, checkout); copyErr != nil {
			return cleanup(review.WrapError(review.ClassInternal, op, fmt.Errorf("move trusted checkout: %w", copyErr)))
		}
		if removeErr := os.RemoveAll(staged); removeErr != nil {
			return cleanup(review.WrapError(review.ClassInternal, op, fmt.Errorf("remove staged checkout: %w", removeErr)))
		}
	}
	return &TrustedTree{Root: root, Checkout: checkout}, nil
}

// Close removes the isolated trusted tree. Repeated calls are safe.
func (t *TrustedTree) Close() error {
	if t == nil || t.Root == "" {
		return nil
	}
	if err := os.RemoveAll(t.Root); err != nil {
		return fmt.Errorf("workspace: remove trusted tree: %w", err)
	}
	t.Root = ""
	t.Checkout = ""
	return nil
}

func copyDirTree(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("source is not a directory")
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())
		entryInfo, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		switch {
		case entryInfo.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(srcPath)
			if err != nil {
				return err
			}
			if err := os.Symlink(target, dstPath); err != nil {
				return err
			}
		case entryInfo.IsDir():
			if err := copyDirTree(srcPath, dstPath); err != nil {
				return err
			}
		case entryInfo.Mode().IsRegular():
			if err := copyFile(srcPath, dstPath, entryInfo.Mode().Perm()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported file type at %s", srcPath)
		}
	}
	return nil
}

func copyFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}
