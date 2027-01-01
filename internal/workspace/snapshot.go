// Package workspace manages isolated Git snapshots and guarded auto-fix
// lifecycles. Snapshots are read-only unless a caller explicitly enables a
// validated fix grant for an existing fix-capable backend.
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
	"sync"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/runtime"
)

// SnapshotOptions configures an isolated read-only workspace snapshot.
type SnapshotOptions struct {
	// SourceDir is the local repository cloned into the snapshot.
	SourceDir string
	// HeadOID is the exact immutable commit checked out detached.
	HeadOID string
	// BaseOID optionally pins the base comparison commit.
	BaseOID string
	// TempParent is the parent directory for the private snapshot root.
	TempParent string
	// OriginURL optionally replaces the clone's origin remote URL.
	OriginURL string
	// PushToken optionally authenticates the guarded fetch/push path via a
	// transient git config environment variable. It is never written into the
	// snapshot or workspace git config.
	PushToken string
	// ScrubOpenCodeConfig removes target-authored OpenCode project config while
	// keeping git status clean.
	ScrubOpenCodeConfig bool

	GitPath string
	// Env is the complete child environment for git and setup commands. Nil
	// constructs an isolated minimal environment under the private root.
	Env []string
	// SourceEnv optionally supplies the parent environment for constructing
	// the isolated child environment when Env is nil. Only allowlisted safe
	// variables (such as PATH) are forwarded.
	SourceEnv []string
	Timeout   time.Duration
	Runner    runtime.Runner
}

// Snapshot is a private, read-only-by-default Git checkout at an immutable
// commit. Close restores git hooks and removes the private root.
type Snapshot struct {
	mu             sync.Mutex
	root           *runtime.TempRoot
	dir            string
	env            []string
	cmd            commandSpec
	headOID        string
	baseOID        string
	headRef        string
	baseRef        string
	hooks          *HookIsolation
	trustedConfig  []byte
	originURL      string
	pushToken      string
	closed         bool
	manager        *Manager
	fixState       fixState
	protectedPaths []string
	last           ChangeSet
}

type fixState struct {
	enabled bool
	grant   policy.FixGrant
	reason  policy.DowngradeReason
	deny    string
}

// NewSnapshot creates a private read-only snapshot checked out detached at
// opts.HeadOID. Any failure or cancellation removes the private root.
func NewSnapshot(ctx context.Context, opts SnapshotOptions) (*Snapshot, error) {
	const op = "NewSnapshot"
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(opts.SourceDir) == "" {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("source directory is required"))
	}
	if !policy.ValidCommitOID(opts.HeadOID) {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("head_oid must be a full commit ID"))
	}
	if opts.BaseOID != "" && !policy.ValidCommitOID(opts.BaseOID) {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("base_oid must be a full commit ID"))
	}
	if err := wrapContextError(op, ctx); err != nil {
		return nil, err
	}
	sourceDir, err := filepath.Abs(opts.SourceDir)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("resolve source directory: %w", err))
	}
	info, err := os.Stat(sourceDir)
	if err != nil || !info.IsDir() {
		return nil, review.WrapError(review.ClassUnavailable, op, fmt.Errorf("source directory %q is not available", opts.SourceDir))
	}

	root, err := runtime.NewTempRoot(opts.TempParent)
	if err != nil {
		return nil, review.WrapError(review.ClassInternal, op, err)
	}
	cleanupRoot := true
	defer func() {
		if cleanupRoot {
			_ = root.Cleanup()
		}
	}()

	env, err := buildIsolatedEnv(root, opts.Env, opts.SourceEnv)
	if err != nil {
		return nil, review.WrapError(review.ClassInternal, op, err)
	}
	hooksDir, err := root.Dir("empty-hooks")
	if err != nil {
		return nil, review.WrapError(review.ClassInternal, op, err)
	}
	cmd := commandSpec{
		gitPath: opts.GitPath,
		env:     env,
		timeout: opts.Timeout,
		runner:  opts.Runner,
	}
	workDir := filepath.Join(root.Path(), "repo")
	result, err := cmd.git(ctx, "", "clone", "--shared", "--no-checkout", sourceDir, workDir)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git clone", result, err))
	}
	if opts.OriginURL != "" {
		result, err = cmd.git(ctx, workDir, "remote", "set-url", "origin", opts.OriginURL)
		if err != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git remote set-url", result, err))
		}
	}
	result, err = cmd.git(ctx, workDir, "checkout", "--detach", opts.HeadOID)
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, commandFailure("git checkout", result, err))
	}
	head, err := cmd.gitOutput(ctx, workDir, "rev-parse", "HEAD")
	if err != nil || head != opts.HeadOID {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, fmt.Errorf("checked-out commit %q does not match %s", head, opts.HeadOID))
	}

	originURL, err := cmd.gitOutput(ctx, workDir, "remote", "get-url", "origin")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, review.WrapError(review.ClassUnavailable, op, errors.New("snapshot origin remote could not be resolved"))
	}

	hooks, err := IsolateHooks(ctx, HookIsolationOptions{
		RepoDir:  workDir,
		HooksDir: hooksDir,
		GitPath:  opts.GitPath,
		Env:      env,
		Timeout:  opts.Timeout,
		Runner:   opts.Runner,
	})
	if err != nil {
		return nil, err
	}
	snapshot := &Snapshot{
		root:      root,
		dir:       workDir,
		env:       env,
		cmd:       cmd,
		headOID:   opts.HeadOID,
		baseOID:   opts.BaseOID,
		hooks:     hooks,
		originURL: strings.TrimSpace(originURL),
		pushToken: strings.TrimSpace(opts.PushToken),
	}
	if err := snapshot.captureTrustedGitConfig(); err != nil {
		_ = snapshot.Close()
		return nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	if opts.ScrubOpenCodeConfig {
		if err := snapshot.ScrubOpenCodeProjectConfig(ctx); err != nil {
			_ = snapshot.Close()
			return nil, err
		}
	}
	cleanupRoot = false
	return snapshot, nil
}

// Dir returns the snapshot working tree path.
func (s *Snapshot) Dir() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dir
}

// Root returns the private snapshot root that contains the working tree.
func (s *Snapshot) Root() string {
	if s == nil || s.root == nil {
		return ""
	}
	return s.root.Path()
}

// HeadOID returns the immutable commit the snapshot was created at.
func (s *Snapshot) HeadOID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headOID
}

// BaseOID returns the optional base comparison commit.
func (s *Snapshot) BaseOID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baseOID
}

// HeadRef returns the checked-out fix branch once fix is enabled, or the value
// supplied by the most recent grant.
func (s *Snapshot) HeadRef() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fixState.enabled {
		return s.fixState.grant.HeadRef
	}
	return s.headRef
}

// BaseRef returns the base branch associated with the snapshot.
func (s *Snapshot) BaseRef() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.baseRef != "" {
		return s.baseRef
	}
	return s.fixState.grant.BaseRef
}

// ReadOnly reports whether the snapshot is still read-only.
func (s *Snapshot) ReadOnly() bool {
	return !s.FixEnabled()
}

// FixEnabled reports whether a validated fix grant is active.
func (s *Snapshot) FixEnabled() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fixState.enabled
}

// Grant returns the current fix grant state, including downgrade reasons.
func (s *Snapshot) Grant() policy.FixGrant {
	if s == nil {
		return policy.FixGrant{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fixState.grant
}

// DowngradeReason returns why fix is disabled, or an empty value.
func (s *Snapshot) DowngradeReason() policy.DowngradeReason {
	if s == nil {
		return policy.DowngradeNone
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fixState.reason
}

// DenyReason returns the human-readable downgrade reason.
func (s *Snapshot) DenyReason() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fixState.deny
}

// ScrubOpenCodeProjectConfig removes target-authored opencode.json/opencode.jsonc
// and .opencode/plugin|tool content, hiding tracked removals with assume-unchanged
// so a fix commit cannot stage them and git status remains clean. Pinned skills
// under .opencode/skills are left for the backend's trusted skill installer.
func (s *Snapshot) ScrubOpenCodeProjectConfig(ctx context.Context) error {
	const op = "Snapshot.ScrubOpenCodeProjectConfig"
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
	result, err := s.cmd.git(ctx, s.dir, "ls-files", "-z", "--", "opencode.json", "opencode.jsonc", ".opencode")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ctxErr
		}
		return review.WrapError(review.ClassUnavailable, op, commandFailure("git ls-files", result, err))
	}
	for _, token := range splitNUL(string(result.Stdout)) {
		if token == "" || token == ".opencode/skills" || strings.HasPrefix(token, ".opencode/skills/") {
			continue
		}
		updateResult, updateErr := s.cmd.git(ctx, s.dir, "update-index", "--assume-unchanged", "--", token)
		if updateErr != nil {
			if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
				return ctxErr
			}
			return review.WrapError(review.ClassUnavailable, op, commandFailure("git update-index", updateResult, updateErr))
		}
	}
	for _, name := range []string{"opencode.json", "opencode.jsonc"} {
		target := filepath.Join(s.dir, name)
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return review.WrapError(review.ClassInternal, op, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	opencodeDir := filepath.Join(s.dir, ".opencode")
	info, err := os.Lstat(opencodeDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return review.WrapError(review.ClassInternal, op, fmt.Errorf("inspect .opencode: %w", err))
	}
	if !info.IsDir() {
		// Remove a symlink itself, never its target. Non-directory entries
		// cannot be traversed by ReadDir without following the link.
		if removeErr := os.Remove(opencodeDir); removeErr != nil {
			return review.WrapError(review.ClassInternal, op, fmt.Errorf("remove .opencode: %w", removeErr))
		}
		return nil
	}
	entries, err := os.ReadDir(opencodeDir)
	if err != nil {
		return review.WrapError(review.ClassInternal, op, fmt.Errorf("read .opencode: %w", err))
	}
	for _, entry := range entries {
		if entry.Name() == "skills" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(opencodeDir, entry.Name())); err != nil {
			return review.WrapError(review.ClassInternal, op, fmt.Errorf("remove .opencode/%s: %w", entry.Name(), err))
		}
	}
	return nil
}

// ChangeSet records HEAD, index, tracked worktree, and untracked changes.
type ChangeSet struct {
	HeadOID          string       `json:"head_oid,omitempty"`
	ExpectedHeadOID  string       `json:"expected_head_oid,omitempty"`
	HeadChanged      bool         `json:"head_changed"`
	IndexChanged     bool         `json:"index_changed"`
	TrackedChanged   bool         `json:"tracked_changed"`
	UntrackedChanged bool         `json:"untracked_changed"`
	Dirty            bool         `json:"dirty"`
	Files            []FileChange `json:"files,omitempty"`
}

// FileChange is one porcelain entry.
type FileChange struct {
	Path           string `json:"path"`
	IndexStatus    string `json:"index_status,omitempty"`
	WorktreeStatus string `json:"worktree_status,omitempty"`
	Untracked      bool   `json:"untracked,omitempty"`
}

// Empty reports whether HEAD and the worktree are untouched.
func (c ChangeSet) Empty() bool {
	return !c.Dirty && !c.HeadChanged && !c.IndexChanged && !c.TrackedChanged && !c.UntrackedChanged && len(c.Files) == 0
}

// DetectChanges inspects dir with git and reports changes to HEAD, index,
// tracked files, and untracked files relative to expectedHeadOID. Git runs
// with a minimal isolated environment and a private HOME so model-writable
// global/system Git config, replace refs, or profile files are never honored.
func DetectChanges(ctx context.Context, dir, expectedHeadOID string) (ChangeSet, error) {
	root, err := runtime.NewTempRoot("")
	if err != nil {
		return ChangeSet{}, review.WrapError(review.ClassInternal, "DetectChanges", err)
	}
	defer func() { _ = root.Cleanup() }()
	home, err := root.Dir("home")
	if err != nil {
		return ChangeSet{}, review.WrapError(review.ClassInternal, "DetectChanges", err)
	}
	env := runtime.BaseEnvironment(os.Environ())
	env = append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"LC_ALL=C",
	)
	cmd := commandSpec{env: env}
	return detectChanges(ctx, cmd, dir, expectedHeadOID)
}

func detectChanges(ctx context.Context, cmd commandSpec, dir, expectedHeadOID string) (ChangeSet, error) {
	const op = "DetectChanges"
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(dir) == "" {
		return ChangeSet{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("snapshot directory is required"))
	}
	if err := wrapContextError(op, ctx); err != nil {
		return ChangeSet{}, err
	}
	var changes ChangeSet
	changes.ExpectedHeadOID = expectedHeadOID
	headResult, err := cmd.git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ChangeSet{}, ctxErr
		}
		return ChangeSet{}, review.WrapError(review.ClassUnavailable, op, commandFailure("git rev-parse HEAD", headResult, err))
	}
	changes.HeadOID = strings.TrimSpace(string(headResult.Stdout))
	changes.HeadChanged = expectedHeadOID != "" && changes.HeadOID != expectedHeadOID

	statusResult, err := cmd.git(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		if ctxErr := wrapContextError(op, ctx); ctxErr != nil {
			return ChangeSet{}, ctxErr
		}
		return ChangeSet{}, review.WrapError(review.ClassUnavailable, op, commandFailure("git status", statusResult, err))
	}
	changes.Files = parsePorcelainZ(statusResult.Stdout)
	for _, file := range changes.Files {
		switch {
		case file.Untracked:
			changes.UntrackedChanged = true
		default:
			if file.IndexStatus != "" {
				changes.IndexChanged = true
			}
			if file.WorktreeStatus != "" {
				changes.TrackedChanged = true
			}
		}
	}
	sort.SliceStable(changes.Files, func(i, j int) bool {
		return changes.Files[i].Path < changes.Files[j].Path
	})
	changes.Dirty = changes.HeadChanged || len(changes.Files) > 0
	return changes, nil
}

func parsePorcelainZ(data []byte) []FileChange {
	tokens := bytes.Split(data, []byte{0})
	files := make([]FileChange, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if len(token) < 3 {
			continue
		}
		x, y := token[0], token[1]
		if token[2] != ' ' {
			continue
		}
		path := string(token[3:])
		file := FileChange{Path: path}
		if x == '?' && y == '?' {
			file.Untracked = true
			file.IndexStatus = "?"
			file.WorktreeStatus = "?"
		} else {
			if x != ' ' && x != '!' {
				file.IndexStatus = string(x)
			}
			if y != ' ' && y != '!' {
				file.WorktreeStatus = string(y)
			}
		}
		files = append(files, file)
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			// Rename/copy entries carry the original path as the next token.
			i++
		}
	}
	return files
}

// Changes returns the current change set. If ctx was cancelled, a bounded
// background context is used so failure/cancellation evidence is still captured.
func (s *Snapshot) Changes(ctx context.Context) (ChangeSet, error) {
	const op = "Snapshot.Changes"
	if s == nil {
		return ChangeSet{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("nil snapshot"))
	}
	if s.isClosed() {
		return ChangeSet{}, review.WrapError(review.ClassUnavailable, op, errors.New("snapshot is closed"))
	}
	runCtx, cancel := fallbackContext(ctx, cleanupTimeout)
	defer cancel()
	return detectChanges(runCtx, s.cmd, s.dir, s.HeadOID())
}

// LastChanges returns the most recently recorded change set, including one
// captured on an operation failure or during Close.
func (s *Snapshot) LastChanges() ChangeSet {
	if s == nil {
		return ChangeSet{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.last
	last.Files = append([]FileChange(nil), s.last.Files...)
	return last
}

func (s *Snapshot) recordChanges() {
	if s == nil {
		return
	}
	dir := s.Dir()
	if dir == "" {
		return
	}
	runCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	changes, err := detectChanges(runCtx, s.cmd, dir, s.HeadOID())
	if err != nil {
		return
	}
	s.mu.Lock()
	s.last = changes
	s.mu.Unlock()
}

// RestoreHooks restores the prior core.hooksPath captured at snapshot creation.
func (s *Snapshot) RestoreHooks(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	hooks := s.hooks
	s.mu.Unlock()
	if hooks == nil {
		return nil
	}
	return hooks.Restore(ctx)
}

// Close records final changes, restores hooks, and removes the private root.
// Repeated calls are safe.
func (s *Snapshot) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	hooks := s.hooks
	root := s.root
	manager := s.manager
	s.mu.Unlock()

	s.recordChanges()
	var errs []error
	if hooks != nil {
		if err := hooks.Restore(context.Background()); err != nil {
			errs = append(errs, err)
		}
	}
	if root != nil {
		if err := root.Cleanup(); err != nil {
			errs = append(errs, review.WrapError(review.ClassInternal, "Snapshot.Close", err))
		}
	}
	if manager != nil {
		manager.removeSnapshot(s)
	}
	return errors.Join(errs...)
}

func (s *Snapshot) checkOpen() error {
	if s == nil {
		return review.WrapError(review.ClassInvalidRequest, "Snapshot", errors.New("nil snapshot"))
	}
	if s.isClosed() {
		return review.WrapError(review.ClassUnavailable, "Snapshot", errors.New("snapshot is closed"))
	}
	return nil
}

func (s *Snapshot) isClosed() bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func splitNUL(value string) []string {
	parts := strings.Split(value, "\x00")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

func splitLines(value string) []string {
	lines := strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}
