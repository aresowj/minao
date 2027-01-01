package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/aresowj/minao/internal/input/repoctx"
	"github.com/aresowj/minao/internal/review"
)

// CommitTree reads files from an immutable commit object, never from the
// working tree or mutable refs.
type CommitTree struct {
	repo *gitRepo
	oid  string
}

var _ repoctx.FileTree = (*CommitTree)(nil)

// NewCommitTree resolves revision to an immutable commit ID and returns a
// read-only tree view over that commit.
func NewCommitTree(ctx context.Context, repoDir, revision string) (*CommitTree, error) {
	const op = "git.NewCommitTree"
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	oid, err := r.resolveCommit(ctx, op, revision)
	if err != nil {
		return nil, err
	}
	return &CommitTree{repo: r, oid: oid}, nil
}

// Label identifies the pinned source in collected context.
func (t *CommitTree) Label() string { return "pinned commit " + t.oid }

// List returns tracked paths at the pinned commit bounded by limit.
func (t *CommitTree) List(ctx context.Context, limit int) ([]string, bool, error) {
	if limit <= 0 {
		limit = repoctx.DefaultMaxFilesListed
	}
	out, truncated, err := t.repo.execLimited(ctx, "git.CommitTree.List", listOutputLimit(limit),
		"ls-tree", "-r", "-z", "--name-only", t.oid)
	if err != nil {
		return nil, false, err
	}
	out = completeNulOutput(out, truncated)
	paths := parseNulPaths(out)
	paths, cut := limitPaths(paths, limit)
	return paths, truncated || cut, nil
}

// Read returns one file's content from the pinned commit, bounded by maxBytes.
func (t *CommitTree) Read(ctx context.Context, filePath string, maxBytes int64) ([]byte, bool, error) {
	cleaned, err := validateTreePath(filePath)
	if err != nil {
		return nil, false, err
	}
	return t.repo.readObject(ctx, t.oid+":"+cleaned, maxBytes)
}

// IndexTree reads files from the staged Git index only. It never reads the
// working tree, so staged review context cannot leak unstaged edits.
type IndexTree struct {
	repo *gitRepo
}

var _ repoctx.FileTree = (*IndexTree)(nil)

// NewIndexTree returns a read-only view over the repository's staged index.
func NewIndexTree(ctx context.Context, repoDir string) (*IndexTree, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	return &IndexTree{repo: r}, nil
}

// Label identifies the index source in collected context.
func (t *IndexTree) Label() string { return "staged Git index (not the working tree)" }

// List returns staged index paths bounded by limit.
func (t *IndexTree) List(ctx context.Context, limit int) ([]string, bool, error) {
	if limit <= 0 {
		limit = repoctx.DefaultMaxFilesListed
	}
	out, truncated, err := t.repo.execLimited(ctx, "git.IndexTree.List", listOutputLimit(limit),
		"ls-files", "-z", "--cached")
	if err != nil {
		return nil, false, err
	}
	out = completeNulOutput(out, truncated)
	paths := dedupePaths(parseNulPaths(out))
	paths, cut := limitPaths(paths, limit)
	return paths, truncated || cut, nil
}

// Read returns one file's content from the staged index.
func (t *IndexTree) Read(ctx context.Context, filePath string, maxBytes int64) ([]byte, bool, error) {
	cleaned, err := validateTreePath(filePath)
	if err != nil {
		return nil, false, err
	}
	oid, err := t.resolveIndexBlob(ctx, cleaned)
	if err != nil {
		return nil, false, err
	}
	return t.repo.readObject(ctx, oid, maxBytes)
}

func (t *IndexTree) resolveIndexBlob(ctx context.Context, cleaned string) (string, error) {
	const op = "git.IndexTree.Read"
	args := []string{"ls-files", "-z", "--stage"}
	limit := listOutputLimit(16)
	if !strings.Contains(cleaned, ":") {
		args = append(args, "--", ":(literal)"+cleaned)
	} else {
		// Paths containing ':' (such as "0:credentials.json") can be rejected
		// as Windows drive-letter paths when passed as Git pathspecs; scan the
		// bounded stage listing instead.
		limit = listOutputLimit(repoctx.DefaultMaxFilesListed)
	}
	out, truncated, err := t.repo.execLimited(ctx, op, limit, args...)
	if err != nil {
		return "", err
	}
	records := out
	if truncated {
		records = completeNulOutput(out, true)
	}
	for _, record := range bytes.Split(records, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab <= 0 {
			continue
		}
		meta := strings.Fields(string(record[:tab]))
		if len(meta) != 3 {
			continue
		}
		mode, oid, stage := meta[0], meta[1], meta[2]
		entryPath := string(record[tab+1:])
		if entryPath != cleaned || stage != "0" {
			continue
		}
		if !strings.HasPrefix(mode, "100") || !validOID(oid) {
			return "", repoctx.ErrNotFound
		}
		return strings.ToLower(oid), nil
	}
	if truncated {
		return "", review.WrapError(review.ClassUnavailable, op, errors.New("git ls-files output exceeded limit"))
	}
	return "", repoctx.ErrNotFound
}

// WorktreeTree reads files from the local working tree (tracked plus
// non-ignored untracked files) for --changes reviews.
type WorktreeTree struct {
	includeUntracked bool
	root             string
	repo             *gitRepo
}

var _ repoctx.FileTree = (*WorktreeTree)(nil)

// NewWorktreeTree returns a read-only working-tree view.
func NewWorktreeTree(ctx context.Context, repoDir string, includeUntracked bool) (*WorktreeTree, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	root := r.dir
	if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil && resolved != "" {
		root = resolved
	}
	return &WorktreeTree{root: root, repo: r, includeUntracked: includeUntracked}, nil
}

// Label identifies the working-tree source in collected context.
func (t *WorktreeTree) Label() string { return "local working tree" }

// List returns tracked and non-ignored untracked paths bounded by limit.
func (t *WorktreeTree) List(ctx context.Context, limit int) ([]string, bool, error) {
	if limit <= 0 {
		limit = repoctx.DefaultMaxFilesListed
	}
	args := []string{"ls-files", "-z", "--cached"}
	if t.includeUntracked {
		args = append(args, "--others", "--exclude-standard")
	}
	out, truncated, err := t.repo.execLimited(ctx, "git.WorktreeTree.List", listOutputLimit(limit), args...)
	if err != nil {
		return nil, false, err
	}
	out = completeNulOutput(out, truncated)
	paths := dedupePaths(parseNulPaths(out))
	paths, cut := limitPaths(paths, limit)
	return paths, truncated || cut, nil
}

// Read returns one regular file from the working tree. Every path component
// is checked for symlinks and os.Root enforces containment, so a tracked file
// under a replaced parent directory can never read outside the repository.
func (t *WorktreeTree) Read(ctx context.Context, filePath string, maxBytes int64) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cleaned, err := validateTreePath(filePath)
	if err != nil {
		return nil, false, err
	}
	relOS := filepath.FromSlash(cleaned)
	if filepath.IsAbs(relOS) || filepath.VolumeName(relOS) != "" {
		return nil, false, repoctx.ErrNotFound
	}
	full := filepath.Join(t.root, relOS)
	rel, err := filepath.Rel(t.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, false, repoctx.ErrNotFound
	}
	root, err := os.OpenRoot(t.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, repoctx.ErrNotFound
		}
		return nil, false, review.WrapError(review.ClassUnavailable, "git.WorktreeTree.Read", err)
	}
	defer root.Close()
	parts := strings.Split(cleaned, "/")
	for i := range parts {
		prefix := filepath.FromSlash(strings.Join(parts[:i+1], "/"))
		info, lstatErr := root.Lstat(prefix)
		if lstatErr != nil {
			if errors.Is(lstatErr, os.ErrNotExist) {
				return nil, false, repoctx.ErrNotFound
			}
			return nil, false, review.WrapError(review.ClassUnavailable, "git.WorktreeTree.Read", lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, false, repoctx.ErrNotFound
		}
		if i < len(parts)-1 {
			if !info.IsDir() {
				return nil, false, repoctx.ErrNotFound
			}
		} else if !info.Mode().IsRegular() {
			return nil, false, repoctx.ErrNotFound
		}
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, repoctx.ErrNotFound
		}
		return nil, false, review.WrapError(review.ClassUnavailable, "git.WorktreeTree.Read", err)
	}
	resolvedRel, relErr := filepath.Rel(t.root, resolved)
	if relErr != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
		return nil, false, repoctx.ErrNotFound
	}
	f, err := root.Open(relOS)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil, false, repoctx.ErrNotFound
		}
		// os.Root reports containment failures as path errors; fail closed so
		// context never falls back to an outside file.
		return nil, false, repoctx.ErrNotFound
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, false, review.WrapError(review.ClassUnavailable, "git.WorktreeTree.Read", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, repoctx.ErrNotFound
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, true, nil
	}
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, review.WrapError(review.ErrorClassOf(ctx.Err()), "git.WorktreeTree.Read", ctx.Err())
		}
		return nil, false, review.WrapError(review.ClassUnavailable, "git.WorktreeTree.Read", err)
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, true, nil
	}
	return data, false, nil
}

func (r *gitRepo) readObject(ctx context.Context, spec string, maxBytes int64) ([]byte, bool, error) {
	const op = "git.tree.Read"
	out, errOut, code, err := r.exec(ctx, nil, nil, "cat-file", "-s", spec)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return nil, false, review.WrapError(review.ClassUnavailable, op, err)
	}
	if code != 0 {
		if ctx.Err() != nil {
			return nil, false, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		// Missing path/spec is expected for deleted files and paths absent from
		// the index or commit; classify as not found without leaking stderr.
		if code == 1 || code == 128 {
			return nil, false, repoctx.ErrNotFound
		}
		return nil, false, wrapGitExit(op, code, errOut)
	}
	size, parseErr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if parseErr != nil || size < 0 {
		return nil, false, review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git cat-file returned invalid size"))
	}
	if maxBytes > 0 && size > maxBytes {
		return nil, true, nil
	}
	data, truncated, err := r.execLimited(ctx, op, maxBytes, "cat-file", "-p", spec)
	if err != nil {
		return nil, false, err
	}
	if truncated || (maxBytes > 0 && int64(len(data)) > maxBytes) {
		return nil, true, nil
	}
	return data, false, nil
}

func (r *gitRepo) execLimited(ctx context.Context, op string, maxBytes int64, args ...string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	fullArgs := make([]string, 0, 6+len(args))
	fullArgs = append(fullArgs, "--no-optional-locks", "--no-pager", "-C", r.dir, "-c", "core.fsmonitor=false")
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(callCtx, "git", fullArgs...)
	cmd.Env = gitEnvironment(nil)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, review.WrapError(review.ClassUnavailable, op, err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, false, review.WrapError(review.ClassUnavailable, op, err)
	}
	var reader io.Reader = stdout
	if maxBytes > 0 {
		reader = io.LimitReader(stdout, maxBytes+1)
	}
	data, readErr := io.ReadAll(reader)
	truncated := maxBytes > 0 && int64(len(data)) > maxBytes
	if truncated {
		data = data[:maxBytes]
		cancel()
	}
	waitErr := cmd.Wait()
	if truncated {
		return data, true, nil
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, false, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return nil, false, review.WrapError(review.ClassUnavailable, op, readErr)
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return nil, false, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			return nil, false, wrapGitExit(op, exitErr.ExitCode(), stderr.Bytes())
		}
		return nil, false, review.WrapError(review.ClassUnavailable, op, waitErr)
	}
	return data, false, nil
}

func completeNulOutput(out []byte, truncated bool) []byte {
	if !truncated {
		return out
	}
	idx := bytes.LastIndexByte(out, 0)
	if idx < 0 {
		return nil
	}
	return out[:idx+1]
}

func listOutputLimit(limit int) int64 {
	max := int64(limit) * 256
	if max < 64*1024 {
		max = 64 * 1024
	}
	if max > 8*1024*1024 {
		max = 8 * 1024 * 1024
	}
	return max
}

func validateTreePath(raw string) (string, error) {
	cleaned, ok := repoctx.CleanPath(raw)
	if !ok {
		return "", review.WrapError(review.ClassInvalidRequest, "git.tree", errors.New("invalid repository path"))
	}
	return cleaned, nil
}

func dedupePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func limitPaths(paths []string, limit int) ([]string, bool) {
	if limit > 0 && len(paths) > limit {
		return paths[:limit], true
	}
	return paths, false
}
