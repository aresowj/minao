package git

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/freshayes/internal/review"
)

// ScopeMode states whether a review ranges from the PR's merge-base or from
// the previous reviewed commit.
type ScopeMode string

const (
	ScopeFull        ScopeMode = "full"
	ScopeIncremental ScopeMode = "incremental"
)

// ScopeRequest describes a PR review scope after trusted metadata resolution.
// HeadSHA, and BaseSHA when supplied, must be full commit IDs; BaseName is the
// base branch name used only to locate origin/<BaseName> when BaseSHA is not
// available in the local clone. Event and LastReviewedSHA come from the
// caller's trusted trigger and prior bot stamp, never from PR-controlled text.
type ScopeRequest struct {
	HeadSHA         string `json:"head_sha"`
	BaseSHA         string `json:"base_sha,omitempty"`
	BaseName        string `json:"base_name,omitempty"`
	Event           string `json:"event"`
	LastReviewedSHA string `json:"last_reviewed_sha,omitempty"`
}

// ScopeResult is the resolved review range and collected material. Skip is
// true only for a successful empty reviewable range; errors are returned
// separately and never masquerade as an empty skip.
type ScopeResult struct {
	Mode            ScopeMode `json:"mode"`
	BaseSHA         string    `json:"base"`
	HeadSHA         string    `json:"head"`
	LastReviewedSHA string    `json:"last_reviewed_sha,omitempty"`
	MergeBase       string    `json:"merge_base,omitempty"`
	BaseMerged      bool      `json:"base_merged,omitempty"`
	Skip            bool      `json:"skip"`
	Reason          string    `json:"reason,omitempty"`
	Changes         ChangeSet `json:"changes"`
}

// ScopeResolver computes PR review scope over a local Git repository. It makes
// no GitHub or network calls; callers fetch and resolve metadata beforehand.
type ScopeResolver struct {
	repoDir string
	opts    DiffOptions
}

// NewScopeResolver constructs a PR scope resolver for a local repository.
func NewScopeResolver(repoDir string, opts DiffOptions) (*ScopeResolver, error) {
	const op = "git.NewScopeResolver"
	if strings.TrimSpace(repoDir) == "" {
		repoDir = "."
	}
	if err := validateDiffOptions(op, opts); err != nil {
		return nil, err
	}
	return &ScopeResolver{
		repoDir: repoDir,
		opts:    cloneDiffOptions(opts),
	}, nil
}

// Resolve ports compute_review_range. Incremental scope is selected only for
// an explicit synchronize event with an existing previous stamp that is an
// ancestor of the head. A clean base merge produces a synthetic local base
// commit that removes merged base-branch changes from the range; conflicts,
// force-pushes, missing history, and non-synchronize events fall back to a
// full merge-base review.
func (s *ScopeResolver) Resolve(ctx context.Context, req ScopeRequest) (ScopeResult, error) {
	const op = "git.ScopeResolver.Resolve"
	if err := ctx.Err(); err != nil {
		return ScopeResult{}, review.WrapError(review.ErrorClassOf(err), op, err)
	}

	headRequest := strings.TrimSpace(req.HeadSHA)
	if !validOID(headRequest) {
		return ScopeResult{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("head_sha must be a full commit ID"))
	}

	r, err := openRepo(ctx, s.repoDir)
	if err != nil {
		return ScopeResult{}, err
	}
	headOID, err := r.resolveCommit(ctx, op, headRequest)
	if err != nil {
		return ScopeResult{}, err
	}
	baseOID, err := r.resolveScopeBase(ctx, op, req)
	if err != nil {
		return ScopeResult{}, err
	}

	mergeBase, err := r.mergeBase(ctx, baseOID, headOID)
	if err != nil {
		if ctx.Err() != nil {
			return ScopeResult{}, err
		}
		mergeBase = ""
	}
	if mergeBase == "" {
		mergeBase = baseOID
	}

	last := ""
	if req.Event == EventSynchronize {
		candidate := strings.ToLower(strings.TrimSpace(req.LastReviewedSHA))
		if validOID(candidate) {
			last = candidate
		}
	}

	stampExists := false
	stampAncestor := false
	if last != "" {
		if _, err := r.resolveCommit(ctx, op, last); err == nil {
			stampExists = true
		} else if ctx.Err() != nil || !errors.Is(err, ErrRevisionNotFound) {
			return ScopeResult{}, err
		}
		if stampExists {
			ancestor, err := r.isAncestor(ctx, last, headOID)
			if err != nil {
				if ctx.Err() != nil {
					return ScopeResult{}, err
				}
				ancestor = false
			}
			stampAncestor = ancestor
		}
	}

	result := ScopeResult{
		HeadSHA:         headOID,
		MergeBase:       mergeBase,
		LastReviewedSHA: last,
	}
	baseName := strings.TrimSpace(req.BaseName)
	if baseName == "" {
		baseName = "base"
	}

	incrementalBase := ""
	baseMerged := false
	if stampAncestor {
		base, err := r.incrementalBase(ctx, baseOID, last, mergeBase)
		if err != nil {
			if ctx.Err() != nil {
				return ScopeResult{}, err
			}
		} else if base != "" {
			incrementalBase = base
			baseMerged = base != last
		}
	}

	if incrementalBase != "" {
		result.Mode = ScopeIncremental
		result.BaseSHA = incrementalBase
		result.BaseMerged = baseMerged
		if baseMerged {
			result.Reason = fmt.Sprintf("new commits since %s, excluding the merged %s changes", shortOID(last), baseName)
		} else {
			result.Reason = fmt.Sprintf("new commits since %s", shortOID(last))
		}
	} else {
		result.Mode = ScopeFull
		result.BaseSHA = mergeBase
		switch {
		case req.Event != EventSynchronize:
			result.Reason = "manual trigger: full review"
		case last == "":
			result.Reason = "no previous AI review stamp: full review"
		case stampAncestor:
			result.Reason = fmt.Sprintf("%s was merged in since %s and cannot be separated from the PR's changes: full review", baseName, shortOID(last))
		default:
			result.Reason = fmt.Sprintf("previous review %s is not an ancestor of the head (rebase or force-push): full review", shortOID(last))
		}
	}

	changes, err := r.diffRange(ctx, op, result.BaseSHA, headOID, s.opts)
	if err != nil {
		return ScopeResult{}, err
	}
	result.Changes = changes
	if len(changes.Files) == 0 {
		result.Skip = true
		switch {
		case baseMerged:
			result.Reason = fmt.Sprintf("only a %s merge or excluded files changed since %s", baseName, shortOID(last))
		case result.Mode == ScopeIncremental:
			result.Reason = fmt.Sprintf("only excluded or generated files changed since %s", shortOID(last))
		default:
			result.Reason = "no reviewable files changed"
		}
	}
	return result, nil
}

func (r *gitRepo) resolveScopeBase(ctx context.Context, op string, req ScopeRequest) (string, error) {
	baseSHA := strings.TrimSpace(req.BaseSHA)
	baseName := strings.TrimSpace(req.BaseName)
	if baseSHA != "" {
		if !validOID(baseSHA) {
			return "", review.WrapError(review.ClassInvalidRequest, op, errors.New("base_sha must be a full commit ID"))
		}
		oid, err := r.resolveCommit(ctx, op, baseSHA)
		if err == nil {
			return oid, nil
		}
		if ctx.Err() != nil || !errors.Is(err, ErrRevisionNotFound) {
			return "", err
		}
		// The metadata base commit can be absent in a shallow clone; fall
		// back to origin/<baseName> like compute_review_range.
	}
	if baseName == "" {
		if baseSHA == "" {
			return "", review.WrapError(review.ClassInvalidRequest, op, errors.New("base_sha or base_name is required"))
		}
		return "", revisionNotFound(op, baseSHA)
	}
	if strings.HasPrefix(baseName, "-") || strings.ContainsAny(baseName, "\x00\r\n") {
		return "", review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("invalid base_name %q", baseName))
	}
	return r.resolveCommit(ctx, op, "origin/"+baseName)
}
