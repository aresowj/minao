// Package git collects review scope and diff material from a local Git
// repository without invoking GitHub or any network service. It treats
// revisions as data, resolves them to immutable commit object IDs, and
// compartmentalizes missing history from empty diffs and command failures.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/review"
)

// Event values accepted by ScopeRequest.Event. Only an explicit synchronize
// event may reuse a prior review stamp incrementally.
const (
	EventSynchronize = "synchronize"
	EventManual      = "manual"
)

// Sentinel errors for caller-side classification.
var (
	ErrNotRepository    = errors.New("git: not a repository")
	ErrRevisionNotFound = errors.New("git: revision not found")
)

// DefaultExclusions returns the review diff pathspecs that never reach a
// model: lockfiles, binaries, build output, snapshots, and generated files.
// The returned slice is a fresh copy.
func DefaultExclusions() []string {
	return []string{
		":!package-lock.json", ":!yarn.lock", ":!pnpm-lock.yaml", ":!go.sum",
		":!node_modules/**", ":!dist/**", ":!build/**", ":!vendor/**", ":!.expo/**",
		":!*.png", ":!*.jpg", ":!*.jpeg", ":!*.gif", ":!*.webp", ":!*.ico", ":!*.pdf",
		":!**/__snapshots__/**", ":!*.snap", ":!*.generated.*",
	}
}

// DiffOptions controls which paths are excluded from collected changes and
// how collected content is filtered and bounded. Zero bounds select safe
// defaults.
type DiffOptions struct {
	// Exclusions are additional Git pathspecs appended after the defaults.
	Exclusions []string
	// NoDefaultExclusions omits DefaultExclusions when true.
	NoDefaultExclusions bool
	// TrustedExclusions are trusted narrowing glob patterns from configuration
	// and trusted .minaoignore files. They are applied after Git pathspecs and
	// can never re-include built-in sensitive paths.
	TrustedExclusions []string
	// IncludeUntracked controls whether LocalChanges adds untracked files. Nil
	// preserves the legacy default (include).
	IncludeUntracked *bool
	// MaxFiles bounds structured file units. Extra in-scope files are counted
	// as truncated coverage.
	MaxFiles int
	// MaxTotalPatchBytes bounds total collected patch evidence.
	MaxTotalPatchBytes int64
	// MaxHunkBytes bounds one collected hunk or diff header.
	MaxHunkBytes int64
	// MaxLegacyDiffBytes bounds the legacy joined Diff string for small
	// reviews. Larger patches stay available as bounded structured units.
	MaxLegacyDiffBytes int64
}

// Change is one file entry reported by git diff --name-status.
type Change struct {
	Status  string `json:"status"`
	Path    string `json:"path"`
	OldPath string `json:"old_path,omitempty"`
}

// ChangeSet is the material collected for a review range or local snapshot.
// Base and Head are resolved commit IDs for committed ranges; Head is empty
// for changes collected from the index or working tree. Files lists each
// changed path using the destination path for renames.
type ChangeSet struct {
	Base        string              `json:"base,omitempty"`
	Head        string              `json:"head,omitempty"`
	Files       []string            `json:"files,omitempty"`
	Changes     []Change            `json:"changes,omitempty"`
	Diff        string              `json:"diff,omitempty"`
	Stat        string              `json:"stat,omitempty"`
	Units       []review.ReviewUnit `json:"units,omitempty"`
	Coverage    *review.Coverage    `json:"coverage,omitempty"`
	Limitations []string            `json:"limitations,omitempty"`
}

// Empty reports that the range contained no reviewable (non-excluded) files.
func (c ChangeSet) Empty() bool {
	return len(c.Files) == 0
}

// ReviewChanges converts the collected change entries into the shared
// untrusted ReviewContext changed-file metadata, preserving status and rename
// source paths. Entries are bounded to the ReviewContext limit and invalid or
// oversized entries are omitted; any omission is reported as a limitation so
// validation never fails a previously reviewable large diff. Returned
// limitations include collected privacy-filtering limitations followed by
// metadata omission/truncation limitations, so callers preserve both.
func (c ChangeSet) ReviewChanges() ([]review.ChangedFile, []string) {
	limitations := append([]string(nil), c.Limitations...)
	if len(c.Changes) == 0 {
		return nil, limitations
	}
	limit := review.MaxReviewChanges
	out := make([]review.ChangedFile, 0, min(len(c.Changes), limit))
	truncated := 0
	invalid := 0
	for _, change := range c.Changes {
		if len(out) >= limit {
			truncated++
			continue
		}
		if !validReviewChangePath(change.Path) ||
			(change.OldPath != "" && !validReviewChangePath(change.OldPath)) ||
			!validReviewChangeStatus(change.Status) {
			invalid++
			continue
		}
		out = append(out, review.ChangedFile{
			Status:  change.Status,
			Path:    change.Path,
			OldPath: change.OldPath,
		})
	}
	if invalid > 0 {
		limitations = append(limitations,
			fmt.Sprintf("Structured changed-path metadata omitted %d invalid or oversized entries.", invalid))
	}
	if truncated > 0 {
		limitations = append(limitations,
			fmt.Sprintf("Structured changed-path metadata was truncated at %d entries; %d entries were not checked against path-specific review rules.", limit, truncated))
	}
	return out, limitations
}

func validReviewChangePath(path string) bool {
	return strings.TrimSpace(path) != "" &&
		len(path) <= review.MaxChangedPathBytes &&
		!strings.ContainsRune(path, 0)
}

func validReviewChangeStatus(status string) bool {
	if len(status) > 16 {
		return false
	}
	for i := 0; i < len(status); i++ {
		c := status[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

type gitRepo struct {
	dir string
}

func openRepo(ctx context.Context, dir string) (*gitRepo, error) {
	const op = "git.openRepo"
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	r := &gitRepo{dir: abs}
	out, errOut, code, err := r.exec(ctx, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		if ctx.Err() != nil {
			return nil, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	if code != 0 {
		msg := strings.TrimSpace(string(errOut))
		if msg == "" {
			msg = "git rev-parse --show-toplevel failed"
		}
		return nil, review.WrapError(review.ClassUnavailable, op, fmt.Errorf("%w: %s", ErrNotRepository, msg))
	}
	root := strings.TrimRight(string(out), "\r\n")
	if root != "" {
		r.dir = filepath.Clean(root)
	}
	return r, nil
}

// RepositoryRoot resolves dir to the top-level directory of its Git working
// tree. It is useful for consumers such as workspace snapshots that require
// the repository root rather than a working-tree subdirectory.
func RepositoryRoot(ctx context.Context, repoDir string) (string, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return "", err
	}
	return r.dir, nil
}

// ResolveCommit resolves a revision to a full commit object ID. Revision text
// is validated as data and never interpolated into a shell.
func ResolveCommit(ctx context.Context, repoDir, revision string) (string, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return "", err
	}
	return r.resolveCommit(ctx, "git.ResolveCommit", revision)
}

func (r *gitRepo) resolveCommit(ctx context.Context, op, revision string) (string, error) {
	rev, err := validateRevision(op, revision)
	if err != nil {
		return "", err
	}
	out, errOut, code, err := r.exec(ctx, nil, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return "", review.WrapError(review.ClassUnavailable, op, err)
	}
	if code != 0 {
		if code == 1 {
			return "", revisionNotFound(op, rev)
		}
		return "", wrapGitExit(op, code, errOut)
	}
	oid := strings.TrimSpace(string(out))
	if !validOID(oid) {
		return "", review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git resolved %q to invalid commit ID %q", rev, oid))
	}
	return strings.ToLower(oid), nil
}

func validateRevision(op, revision string) (string, error) {
	rev := strings.TrimSpace(revision)
	if rev == "" {
		return "", review.WrapError(review.ClassInvalidRequest, op, errors.New("revision is required"))
	}
	if strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\x00\r\n") {
		return "", review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("invalid revision %q", revision))
	}
	return rev, nil
}

func revisionNotFound(op, rev string) error {
	return review.WrapError(review.ClassUnavailable, op, fmt.Errorf("%w: %s", ErrRevisionNotFound, rev))
}

// MergeBase returns the merge-base commit ID of two revisions, or an empty
// string when they share no common ancestor.
func MergeBase(ctx context.Context, repoDir, a, b string) (string, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return "", err
	}
	const op = "git.MergeBase"
	ao, err := r.resolveCommit(ctx, op, a)
	if err != nil {
		return "", err
	}
	bo, err := r.resolveCommit(ctx, op, b)
	if err != nil {
		return "", err
	}
	return r.mergeBase(ctx, ao, bo)
}

func (r *gitRepo) mergeBase(ctx context.Context, a, b string) (string, error) {
	const op = "git.mergeBase"
	out, errOut, code, err := r.exec(ctx, nil, nil, "merge-base", a, b)
	if err != nil {
		if ctx.Err() != nil {
			return "", review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return "", review.WrapError(review.ClassUnavailable, op, err)
	}
	if code == 1 {
		return "", nil
	}
	if code != 0 {
		return "", wrapGitExit(op, code, errOut)
	}
	oid := strings.TrimSpace(string(out))
	if oid == "" {
		return "", nil
	}
	if !validOID(oid) {
		return "", review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git merge-base returned invalid commit ID %q", oid))
	}
	return strings.ToLower(oid), nil
}

// IsAncestor reports whether ancestor is an ancestor of descendant.
func IsAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return false, err
	}
	const op = "git.IsAncestor"
	ao, err := r.resolveCommit(ctx, op, ancestor)
	if err != nil {
		return false, err
	}
	do, err := r.resolveCommit(ctx, op, descendant)
	if err != nil {
		return false, err
	}
	return r.isAncestor(ctx, ao, do)
}

func (r *gitRepo) isAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	const op = "git.isAncestor"
	_, errOut, code, err := r.exec(ctx, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err != nil {
		if ctx.Err() != nil {
			return false, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return false, review.WrapError(review.ClassUnavailable, op, err)
	}
	switch code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, wrapGitExit(op, code, errOut)
	}
}

// IncrementalBase ports incremental_review_base. It returns lastOID unchanged
// when the base branch has not been merged into the PR since lastOID.
// Otherwise it returns a deterministic local synthetic commit combining
// lastOID with the current merge-base, so diffing from it excludes merged base
// commits. A conflict or unavailable merge-tree returns an error so callers
// can fall back to a full review.
func IncrementalBase(ctx context.Context, repoDir, baseOID, lastOID, mergeBaseOID string) (string, error) {
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return "", err
	}
	const op = "git.IncrementalBase"
	base, err := resolveRequiredOID(ctx, r, op, "base", baseOID)
	if err != nil {
		return "", err
	}
	last, err := resolveRequiredOID(ctx, r, op, "last reviewed", lastOID)
	if err != nil {
		return "", err
	}
	mergeBase, err := resolveRequiredOID(ctx, r, op, "merge base", mergeBaseOID)
	if err != nil {
		return "", err
	}
	return r.incrementalBase(ctx, base, last, mergeBase)
}

func (r *gitRepo) incrementalBase(ctx context.Context, baseOID, lastOID, mergeBaseOID string) (string, error) {
	const op = "git.incrementalBase"
	lastMergeBase, err := r.mergeBase(ctx, baseOID, lastOID)
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return lastOID, nil
	}
	if lastMergeBase == "" || lastMergeBase == mergeBaseOID {
		return lastOID, nil
	}
	isAncestor, err := r.isAncestor(ctx, mergeBaseOID, lastOID)
	if err != nil && ctx.Err() != nil {
		return "", err
	}
	if err == nil && isAncestor {
		return lastOID, nil
	}

	out, errOut, code, err := r.exec(ctx, nil, nil, "merge-tree", "--write-tree", lastOID, mergeBaseOID)
	if err != nil {
		if ctx.Err() != nil {
			return "", review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return "", review.WrapError(review.ClassUnavailable, op, err)
	}
	if code != 0 {
		return "", wrapGitExit(op, code, errOut)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	tree := strings.TrimSpace(first)
	if !validOID(tree) {
		return "", review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git merge-tree returned invalid tree ID %q", tree))
	}

	message := fmt.Sprintf("pr-review: %s with %s merged (incremental review base)", shortOID(lastOID), shortOID(mergeBaseOID))
	env := map[string]string{
		"GIT_AUTHOR_NAME":     "pr-review",
		"GIT_AUTHOR_EMAIL":    "pr-review@localhost",
		"GIT_AUTHOR_DATE":     "1970-01-01T00:00:00Z",
		"GIT_COMMITTER_NAME":  "pr-review",
		"GIT_COMMITTER_EMAIL": "pr-review@localhost",
		"GIT_COMMITTER_DATE":  "1970-01-01T00:00:00Z",
	}
	commitOut, commitErr, commitCode, commitRunErr := r.exec(ctx, nil, env, "commit-tree", tree, "-p", lastOID, "-p", mergeBaseOID, "-m", message)
	if commitRunErr != nil {
		if ctx.Err() != nil {
			return "", review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return "", review.WrapError(review.ClassUnavailable, op, commitRunErr)
	}
	if commitCode != 0 {
		return "", wrapGitExit(op, commitCode, commitErr)
	}
	commit := strings.TrimSpace(string(commitOut))
	if !validOID(commit) {
		return "", review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git commit-tree returned invalid commit ID %q", commit))
	}
	return strings.ToLower(commit), nil
}

func resolveRequiredOID(ctx context.Context, r *gitRepo, op, name, value string) (string, error) {
	v := strings.TrimSpace(value)
	if !validOID(v) {
		return "", review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("%s must be a full commit ID", name))
	}
	oid, err := r.resolveCommit(ctx, op, v)
	if err != nil {
		return "", err
	}
	return oid, nil
}

// DiffCommits collects the changed-file list, stat, and diff text between two
// revisions after applying the configured pathspec exclusions. Both sides are
// resolved to immutable commit IDs first.
func DiffCommits(ctx context.Context, repoDir, base, head string, opts DiffOptions) (ChangeSet, error) {
	const op = "git.DiffCommits"
	if err := validateDiffOptions(op, opts); err != nil {
		return ChangeSet{}, err
	}
	r, err := openRepo(ctx, repoDir)
	if err != nil {
		return ChangeSet{}, err
	}
	baseOID, err := r.resolveCommit(ctx, op, base)
	if err != nil {
		return ChangeSet{}, err
	}
	headOID, err := r.resolveCommit(ctx, op, head)
	if err != nil {
		return ChangeSet{}, err
	}
	return r.diffRange(ctx, op, baseOID, headOID, opts)
}

type diffMode int

const (
	diffRange diffMode = iota
	diffIndex
	diffWorktree
)

func (r *gitRepo) diffRange(ctx context.Context, op, baseOID, headOID string, opts DiffOptions) (ChangeSet, error) {
	return r.diff(ctx, op, diffRange, baseOID, headOID, opts, nil)
}

func (r *gitRepo) diffIndex(ctx context.Context, op, baseTree string, opts DiffOptions) (ChangeSet, error) {
	return r.diff(ctx, op, diffIndex, baseTree, "", opts, nil)
}

func (r *gitRepo) diffWorktree(ctx context.Context, baseTree string, opts DiffOptions, env map[string]string) (ChangeSet, error) {
	return r.diff(ctx, "git.LocalSource", diffWorktree, baseTree, "", opts, env)
}

func (r *gitRepo) diff(ctx context.Context, op string, mode diffMode, base, head string, opts DiffOptions, env map[string]string) (ChangeSet, error) {
	opts = opts.normalized()
	policy, err := privacy.NewPolicy(opts.TrustedExclusions)
	if err != nil {
		return ChangeSet{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("trusted exclusions: %w", err))
	}
	pathspecs := exclusionPathspecs(opts)
	nameBaseArgs := []string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", "--name-status", "-z"}
	if mode == diffIndex {
		nameBaseArgs = append(nameBaseArgs, "--cached")
	}
	appendTarget := func(args []string, targetPaths []string, includePathspecs bool) []string {
		switch mode {
		case diffRange:
			args = append(args, base, head)
		case diffIndex, diffWorktree:
			args = append(args, base)
		}
		if len(targetPaths) > 0 {
			args = append(args, "--")
			for _, targetPath := range targetPaths {
				args = append(args, ":(literal)"+targetPath)
			}
		} else if includePathspecs && len(pathspecs) > 0 {
			args = append(args, "--")
			args = append(args, pathspecs...)
		}
		return args
	}

	selectedOut, selectedTruncated, err := r.runBounded(ctx, nil, env, DefaultMaxNameStatusBytes, appendTarget(append([]string(nil), nameBaseArgs...), nil, true)...)
	if err != nil {
		if ctx.Err() != nil {
			return ChangeSet{}, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return ChangeSet{}, review.WrapError(review.ClassUnavailable, op, err)
	}
	changes, err := parseNameStatus(selectedOut)
	if err != nil {
		if selectedTruncated {
			changes = parseNameStatusLenient(selectedOut)
		} else {
			return ChangeSet{}, review.WrapError(review.ClassInternal, op, err)
		}
	}
	cs := ChangeSet{Base: base}
	if mode == diffRange {
		cs.Head = head
	}

	// Account for deliberate exclusions without leaking excluded content. A
	// truncated selected listing cannot distinguish excluded paths from the
	// unknown in-scope tail, so exclusions are only counted when complete.
	excludedCount := 0
	if len(pathspecs) > 0 && !selectedTruncated {
		allOut, allTruncated, allErr := r.runBounded(ctx, nil, env, DefaultMaxNameStatusBytes, appendTarget(append([]string(nil), nameBaseArgs...), nil, false)...)
		if allErr != nil {
			if ctx.Err() != nil {
				return ChangeSet{}, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
			}
		} else if allChanges, parseErr := parseNameStatus(allOut); parseErr == nil && !allTruncated {
			excludedCount = len(allChanges) - len(changes)
			if excludedCount < 0 {
				excludedCount = 0
			}
		}
	}
	coverage := &review.Coverage{Excluded: excludedCount}
	var limitations []string
	addLimitation := func(format string, args ...any) {
		const maxLimitations = 64
		if len(limitations) > maxLimitations {
			return
		}
		if len(limitations) == maxLimitations {
			limitations = append(limitations, fmt.Sprintf("additional skipped material omitted after %d entries", maxLimitations))
			return
		}
		message, _ := privacy.RedactContent(fmt.Sprintf(format, args...))
		limitations = append(limitations, message)
	}
	if selectedTruncated {
		// The truncated tail is in-scope evidence that could not be listed.
		coverage.Truncated = 1
		addLimitation("git changed-file list exceeded the %d-byte collection limit", DefaultMaxNameStatusBytes)
	}

	kept := make([]Change, 0, len(changes))
	for _, change := range changes {
		skipped := false
		if decision := policy.DecidePath(change.Path, false); decision.Excluded {
			skipped = true
			if !decision.Silent {
				redactedPath, _ := privacy.RedactContent(change.Path)
				addLimitation("skipped %s Git path %q", decision.Reason, redactedPath)
			}
		}
		if !skipped && change.OldPath != "" {
			if decision := policy.DecidePath(change.OldPath, false); decision.Excluded {
				skipped = true
				if !decision.Silent {
					redactedPath, _ := privacy.RedactContent(change.OldPath)
					addLimitation("skipped %s Git path %q", decision.Reason, redactedPath)
				}
			}
		}
		if !skipped {
			if redactedPath, changed := privacy.RedactContent(change.Path); changed {
				skipped = true
				addLimitation("skipped sensitive-content Git path %q", redactedPath)
			}
		}
		if !skipped && change.OldPath != "" {
			if redactedPath, changed := privacy.RedactContent(change.OldPath); changed {
				skipped = true
				addLimitation("skipped sensitive-content Git path %q", redactedPath)
			}
		}
		if skipped {
			coverage.Excluded++
			continue
		}
		kept = append(kept, change)
	}

	selectedTotal := len(kept)
	if selectedTotal > opts.MaxFiles {
		kept = kept[:opts.MaxFiles]
		addLimitation("git changed-file list was capped at %d files; %d additional changed files were not collected", opts.MaxFiles, selectedTotal-opts.MaxFiles)
	}
	coverage.Selected = selectedTotal
	if selectedTotal == 0 {
		cs.Limitations = limitations
		if coverage.Excluded > 0 || coverage.Truncated > 0 {
			cs.Coverage = coverage
		}
		return cs, nil
	}
	cs.Changes = kept
	cs.Files = make([]string, 0, len(kept))
	for _, change := range kept {
		redactedPath, changed := privacy.RedactContent(change.Path)
		if changed {
			addLimitation("redacted sensitive content in Git path")
			redactedPath = "[REDACTED]"
		}
		cs.Files = append(cs.Files, redactedPath)
	}
	var targetPaths []string
	if selectedTruncated || len(kept) != len(changes) {
		seen := make(map[string]bool, len(kept)*2)
		for _, change := range kept {
			for _, candidate := range []string{change.OldPath, change.Path} {
				if candidate == "" || seen[candidate] {
					continue
				}
				seen[candidate] = true
				targetPaths = append(targetPaths, candidate)
			}
		}
	}

	statArgs := appendTarget([]string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "-M", "--stat"}, targetPaths, true)
	statOut, statTruncated, statErr := r.runBounded(ctx, nil, env, DefaultMaxStatBytes, statArgs...)
	if statErr != nil {
		if ctx.Err() != nil {
			return ChangeSet{}, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return ChangeSet{}, review.WrapError(review.ClassUnavailable, op, statErr)
	}
	stat, statRedacted := privacy.RedactContent(strings.TrimRight(string(statOut), "\r\n"))
	if statRedacted {
		addLimitation("redacted sensitive content in Git stat")
	}
	cs.Stat = stat
	if statTruncated {
		addLimitation("git diff stat exceeded the %d-byte collection limit", DefaultMaxStatBytes)
	}

	diff, units, patchLimitations, patchErr := r.collectPatch(ctx, op, mode, base, head, opts, env, kept, targetPaths, coverage)
	if patchErr != nil {
		return ChangeSet{}, patchErr
	}
	for _, limitation := range patchLimitations {
		addLimitation("%s", limitation)
	}
	cs.Diff = diff
	cs.Units = units
	cs.Limitations = limitations
	cs.Coverage = coverage
	return cs, nil
}

func parseNameStatus(data []byte) ([]Change, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != 0 {
		return nil, errors.New("git diff --name-status output is not NUL terminated")
	}
	fields := bytes.Split(data[:len(data)-1], []byte{0})
	changes := make([]Change, 0, len(fields)/2)
	for i := 0; i < len(fields); {
		status := string(fields[i])
		i++
		if len(status) == 0 {
			return nil, errors.New("git diff --name-status returned an empty status")
		}
		switch status[0] {
		case 'R', 'C':
			if i+1 >= len(fields) {
				return nil, errors.New("git diff --name-status returned a truncated rename entry")
			}
			oldPath := string(fields[i])
			newPath := string(fields[i+1])
			i += 2
			if oldPath == "" || newPath == "" {
				return nil, errors.New("git diff --name-status returned an empty rename path")
			}
			changes = append(changes, Change{Status: status, OldPath: oldPath, Path: newPath})
		default:
			if i >= len(fields) {
				return nil, errors.New("git diff --name-status returned a truncated entry")
			}
			path := string(fields[i])
			i++
			if path == "" {
				return nil, errors.New("git diff --name-status returned an empty path")
			}
			changes = append(changes, Change{Status: status, Path: path})
		}
	}
	return changes, nil
}

// parseNameStatusLenient salvages complete entries from a truncated NUL list.
// Trailing bytes after the last NUL are an incomplete record and are discarded.
func parseNameStatusLenient(data []byte) []Change {
	lastNul := bytes.LastIndexByte(data, 0)
	if lastNul < 0 {
		return nil
	}
	data = data[:lastNul]
	fields := bytes.Split(data, []byte{0})
	changes := make([]Change, 0, len(fields)/2)
	for i := 0; i < len(fields); {
		if i >= len(fields) || len(fields[i]) == 0 {
			break
		}
		status := string(fields[i])
		i++
		switch status[0] {
		case 'R', 'C':
			if i+1 >= len(fields) || len(fields[i]) == 0 || len(fields[i+1]) == 0 {
				return changes
			}
			changes = append(changes, Change{Status: status, OldPath: string(fields[i]), Path: string(fields[i+1])})
			i += 2
		default:
			if i >= len(fields) || len(fields[i]) == 0 {
				return changes
			}
			changes = append(changes, Change{Status: status, Path: string(fields[i])})
			i++
		}
	}
	return changes
}

func exclusionPathspecs(opts DiffOptions) []string {
	var pathspecs []string
	if !opts.NoDefaultExclusions {
		pathspecs = append(pathspecs, DefaultExclusions()...)
	}
	pathspecs = append(pathspecs, opts.Exclusions...)
	return pathspecs
}

func validateDiffOptions(op string, opts DiffOptions) error {
	for i, exclusion := range opts.Exclusions {
		if strings.ContainsRune(exclusion, 0) {
			return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("exclusions[%d] contains NUL", i))
		}
	}
	if _, err := privacy.NewPolicy(opts.TrustedExclusions); err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("trusted exclusions: %w", err))
	}
	return validateDiffBounds(op, opts)
}

func cloneDiffOptions(opts DiffOptions) DiffOptions {
	cloned := opts
	cloned.Exclusions = append([]string(nil), opts.Exclusions...)
	cloned.TrustedExclusions = append([]string(nil), opts.TrustedExclusions...)
	if opts.IncludeUntracked != nil {
		value := *opts.IncludeUntracked
		cloned.IncludeUntracked = &value
	}
	return cloned
}

func (r *gitRepo) run(ctx context.Context, op string, stdin []byte, env map[string]string, args ...string) ([]byte, error) {
	out, errOut, code, err := r.exec(ctx, stdin, env, args...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, review.WrapError(review.ErrorClassOf(ctx.Err()), op, ctx.Err())
		}
		return nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	if code != 0 {
		return nil, wrapGitExit(op, code, errOut)
	}
	return out, nil
}

func (r *gitRepo) exec(ctx context.Context, stdin []byte, extraEnv map[string]string, args ...string) ([]byte, []byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, -1, err
	}
	cmd := exec.CommandContext(ctx, "git", r.gitArgs(args...)...)
	cmd.Env = gitEnvironment(extraEnv)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), stderr.Bytes(), 0, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return stdout.Bytes(), stderr.Bytes(), -1, ctxErr
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.Bytes(), stderr.Bytes(), exitErr.ExitCode(), nil
	}
	return stdout.Bytes(), stderr.Bytes(), -1, err
}

func gitEnvironment(extra map[string]string) []string {
	overrides := map[string]string{
		"GIT_OPTIONAL_LOCKS":  "0",
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_PAGER":           "cat",
		"LC_ALL":              "C",
	}
	for key, value := range extra {
		overrides[key] = value
	}
	base := os.Environ()
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		name := entry
		if i := strings.IndexByte(entry, '='); i >= 0 {
			name = entry[:i]
		}
		if _, replaced := overrides[name]; replaced {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

func wrapGitExit(op string, code int, stderr []byte) error {
	msg := strings.TrimSpace(string(stderr))
	if len(msg) > 4096 {
		msg = msg[:4096] + "..."
	}
	if msg == "" {
		return review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git exited with status %d", code))
	}
	return review.WrapError(review.ClassUnavailable, op, fmt.Errorf("git exited with status %d: %s", code, msg))
}

func validOID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func shortOID(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}
