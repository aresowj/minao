package git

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

	"github.com/aresowj/minao/internal/review"
)

// LocalMode selects which local Git state a LocalSource collects.
type LocalMode string

const (
	// LocalChanges collects staged and unstaged tracked changes plus relevant
	// untracked files compared with HEAD (or the empty tree before the first
	// commit).
	LocalChanges LocalMode = "changes"
	// LocalStaged collects only the staged index compared with HEAD (or the
	// empty tree before the first commit).
	LocalStaged LocalMode = "staged"
	// LocalBranch compares a branch's merge-base with Base to Head.
	LocalBranch LocalMode = "branch"
)

// LocalOptions configures a LocalSource. RepoDir defaults to the current
// directory. For LocalBranch, Base is required and Head defaults to HEAD.
type LocalOptions struct {
	RepoDir string
	Mode    LocalMode
	Base    string
	Head    string
	DiffOptions
}

// LocalSource implements review.InputSource over a local Git repository.
// Collection is read-only: temporary index copies are removed before return.
type LocalSource struct {
	opts LocalOptions
}

var _ review.InputSource = (*LocalSource)(nil)

// NewLocalSource validates options and returns a local Git input source.
func NewLocalSource(opts LocalOptions) (*LocalSource, error) {
	const op = "git.NewLocalSource"
	if opts.Mode == "" {
		opts.Mode = LocalChanges
	}
	switch opts.Mode {
	case LocalChanges, LocalStaged, LocalBranch:
	default:
		return nil, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("unknown local mode %q", opts.Mode))
	}
	if opts.Mode == LocalBranch {
		if strings.TrimSpace(opts.Base) == "" {
			return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("base is required for branch comparison"))
		}
		if strings.TrimSpace(opts.Head) == "" {
			opts.Head = "HEAD"
		}
	}
	if strings.TrimSpace(opts.RepoDir) == "" {
		opts.RepoDir = "."
	}
	if err := validateDiffOptions(op, opts.DiffOptions); err != nil {
		return nil, err
	}
	opts.DiffOptions = cloneDiffOptions(opts.DiffOptions)
	return &LocalSource{opts: opts}, nil
}

// Changes collects the configured local changes. An empty ChangeSet is a
// successful result; a Git command failure returns an error.
func (s *LocalSource) Changes(ctx context.Context) (ChangeSet, error) {
	collected, err := s.collect(ctx)
	if err != nil {
		return ChangeSet{}, err
	}
	return collected.changes, nil
}

type localCollected struct {
	changes ChangeSet
	git     *review.GitScope
}

func (s *LocalSource) collect(ctx context.Context) (localCollected, error) {
	const op = "git.LocalSource"
	if err := ctx.Err(); err != nil {
		return localCollected{}, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	r, err := openRepo(ctx, s.opts.RepoDir)
	if err != nil {
		return localCollected{}, err
	}
	switch s.opts.Mode {
	case LocalStaged:
		base, err := localBaseTree(ctx, r)
		if err != nil {
			return localCollected{}, err
		}
		changes, err := r.diffIndex(ctx, op, base, s.opts.DiffOptions)
		if err != nil {
			return localCollected{}, err
		}
		return localCollected{changes: changes}, nil

	case LocalBranch:
		baseOID, err := r.resolveCommit(ctx, op, s.opts.Base)
		if err != nil {
			return localCollected{}, err
		}
		headOID, err := r.resolveCommit(ctx, op, s.opts.Head)
		if err != nil {
			return localCollected{}, err
		}
		mergeBase, err := r.mergeBase(ctx, baseOID, headOID)
		if err != nil {
			if ctx.Err() != nil {
				return localCollected{}, err
			}
			mergeBase = ""
		}
		if mergeBase == "" {
			mergeBase = baseOID
		}
		changes, err := r.diffRange(ctx, op, mergeBase, headOID, s.opts.DiffOptions)
		if err != nil {
			return localCollected{}, err
		}
		return localCollected{
			changes: changes,
			git: &review.GitScope{
				BaseSHA:   baseOID,
				HeadSHA:   headOID,
				MergeBase: mergeBase,
			},
		}, nil

	default: // LocalChanges
		base, err := localBaseTree(ctx, r)
		if err != nil {
			return localCollected{}, err
		}
		changes, err := r.diffWorktreeWithUntracked(ctx, base, s.opts.DiffOptions)
		if err != nil {
			return localCollected{}, err
		}
		return localCollected{changes: changes}, nil
	}
}

// Collect implements review.InputSource. It returns labeled changed-file,
// stat, and diff blocks; empty changes yield a valid context with an explicit
// no-changes label rather than an error.
func (s *LocalSource) Collect(ctx context.Context, _ review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.collect(ctx)
	if err != nil {
		return review.ReviewContext{}, err
	}
	changes, changeLimitations := collected.changes.ReviewChanges()
	context := review.ReviewContext{
		Git:         collected.git,
		Units:       append([]review.ReviewUnit(nil), collected.changes.Units...),
		Coverage:    cloneCoverage(collected.changes.Coverage),
		Changes:     changes,
		Limitations: changeLimitations,
	}

	filesText := "(no reviewable changes)"
	if len(collected.changes.Files) > 0 {
		filesText = strings.Join(collected.changes.Files, "\n")
	}
	context.Text = append(context.Text, review.LabeledText{
		Label: "git:changed-files",
		Text:  filesText,
	})
	if collected.changes.Stat != "" {
		context.Text = append(context.Text, review.LabeledText{
			Label: "git:stat",
			Text:  collected.changes.Stat,
		})
	}
	if collected.changes.Diff != "" {
		context.Text = append(context.Text, review.LabeledText{
			Label: "git:diff",
			Text:  collected.changes.Diff,
		})
	}
	return context, nil
}

func localBaseTree(ctx context.Context, r *gitRepo) (string, error) {
	head, err := r.resolveCommit(ctx, "git.LocalSource", "HEAD")
	if err == nil {
		return head, nil
	}
	if errors.Is(err, ErrRevisionNotFound) {
		return r.emptyTreeOID(ctx)
	}
	return "", err
}

func (r *gitRepo) emptyTreeOID(ctx context.Context) (string, error) {
	const op = "git.emptyTreeOID"
	out, err := r.run(ctx, op, nil, nil, "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(out))
	if !validOID(oid) {
		return "", review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git hash-object returned invalid empty tree ID %q", oid))
	}
	return strings.ToLower(oid), nil
}

func (r *gitRepo) diffWorktreeWithUntracked(ctx context.Context, baseTree string, opts DiffOptions) (ChangeSet, error) {
	const op = "git.LocalSource"
	var untracked []string
	if opts.IncludeUntracked == nil || *opts.IncludeUntracked {
		var err error
		untracked, err = r.untrackedFiles(ctx, opts)
		if err != nil {
			return ChangeSet{}, err
		}
	}

	if len(untracked) == 0 {
		return r.diffWorktree(ctx, baseTree, opts, nil)
	}

	tmpDir, err := os.MkdirTemp("", "minao-git-index-")
	if err != nil {
		return ChangeSet{}, review.WrapError(review.ClassInternal, op, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	tempIndex := filepath.Join(tmpDir, "index")

	gitDirOut, err := r.run(ctx, op, nil, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ChangeSet{}, err
	}
	gitDir := strings.TrimRight(string(gitDirOut), "\r\n")
	realIndex := filepath.Join(gitDir, "index")
	var realIndexModTime time.Time
	hasRealIndex := false
	realFile, err := os.Open(realIndex)
	if err == nil {
		info, statErr := realFile.Stat()
		if statErr != nil {
			_ = realFile.Close()
			return ChangeSet{}, review.WrapError(review.ClassInternal, op, statErr)
		}
		indexBytes, readErr := io.ReadAll(realFile)
		_ = realFile.Close()
		if readErr != nil {
			return ChangeSet{}, review.WrapError(review.ClassInternal, op, readErr)
		}
		if err := os.WriteFile(tempIndex, indexBytes, 0600); err != nil {
			return ChangeSet{}, review.WrapError(review.ClassInternal, op, err)
		}
		realIndexModTime = info.ModTime()
		hasRealIndex = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return ChangeSet{}, review.WrapError(review.ClassInternal, op, err)
	}

	env := map[string]string{"GIT_INDEX_FILE": tempIndex}
	if err := r.addIntentToAdd(ctx, untracked, env); err != nil {
		return ChangeSet{}, err
	}
	if hasRealIndex {
		if err := os.Chtimes(tempIndex, realIndexModTime, realIndexModTime); err != nil {
			return ChangeSet{}, review.WrapError(review.ClassInternal, op, err)
		}
	}
	return r.diffWorktree(ctx, baseTree, opts, env)
}

func (r *gitRepo) untrackedFiles(ctx context.Context, opts DiffOptions) ([]string, error) {
	const op = "git.LocalSource.untracked"
	args := []string{"ls-files", "--others", "--exclude-standard", "-z"}
	pathspecs := exclusionPathspecs(opts)
	if len(pathspecs) > 0 {
		args = append(args, "--")
		args = append(args, pathspecs...)
	}
	out, err := r.run(ctx, op, nil, nil, args...)
	if err != nil {
		return nil, err
	}
	return parseNulPaths(out), nil
}

func (r *gitRepo) addIntentToAdd(ctx context.Context, paths []string, env map[string]string) error {
	const op = "git.LocalSource.intentToAdd"
	var input bytes.Buffer
	for _, path := range paths {
		// The literal magic keeps a filename that starts with pathspec magic
		// or a colon literal; the NUL terminator preserves spaces and newlines.
		input.WriteString(":(literal)")
		input.WriteString(path)
		input.WriteByte(0)
	}
	_, err := r.run(ctx, op, input.Bytes(), env,
		"add", "--intent-to-add", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

func parseNulPaths(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	paths := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		paths = append(paths, string(part))
	}
	return paths
}

func cloneCoverage(c *review.Coverage) *review.Coverage {
	if c == nil {
		return nil
	}
	copy := *c
	return &copy
}
