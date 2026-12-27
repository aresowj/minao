// Package local implements review target preparation for explicit material and
// local Git targets. Material preparation never requires a repository, Git, or
// GitHub. Git preparation only reads the configured local repository and uses
// isolated snapshots for pinned base reviews.
package local

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aresowj/minao/internal/app"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/input/repoctx"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

const (
	materialInstructions = "Review the supplied material for correctness, security risks, unclear assumptions, and actionable defects. Report only findings supported by the material with exact locations and end with the required review verdict line."
	gitInstructions      = "Review %s for correctness, security vulnerabilities, regressions, and maintainability. Focus on the changed lines and their impact, report only actionable findings with exact locations, and end with the required review verdict line."
)

// Options configures a local preparer. RepoDir defaults to the current
// directory for Git targets and is unused for material targets. Limits is the
// trusted material collector limit override; its zero value selects
// material.DefaultLimits.
type Options struct {
	RepoDir    string
	TempParent string
	Limits     material.Limits
}

// Preparer implements app.TargetPreparer for local material and Git targets.
type Preparer struct {
	opts Options
}

var _ app.TargetPreparer = (*Preparer)(nil)

// NewPreparer returns an instance-owned local target preparer.
func NewPreparer(opts Options) *Preparer {
	return &Preparer{opts: opts}
}

// Prepare builds a review request and input source for a local material or
// Git target. Local targets never publish, request reviewers, or enable
// guarded auto-fix.
func (p *Preparer) Prepare(ctx context.Context, target app.TargetSpec, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	const op = "local.prepare"
	if ctx == nil {
		ctx = context.Background()
	}
	if p == nil {
		return nil, review.WrapError(review.ClassInternal, op, errors.New("preparer is nil"))
	}
	if err := ctx.Err(); err != nil {
		return nil, review.WrapError(review.ErrorClassOf(err), op, err)
	}
	if err := target.Validate(); err != nil {
		return nil, err
	}
	if opts.Publish {
		return nil, review.WrapError(review.ClassUnsupported, op,
			errors.New("local targets cannot publish results"))
	}
	if opts.Fix {
		return nil, review.WrapError(review.ClassUnsupported, op,
			errors.New("local targets do not support auto-fix"))
	}
	if len(opts.Reviewers) > 0 {
		return nil, review.WrapError(review.ClassUnsupported, op,
			errors.New("local targets do not support reviewer requests"))
	}
	switch target.Kind {
	case app.TargetKindMaterial:
		return p.prepareMaterial(target.Material, opts)
	case app.TargetKindGit:
		return p.prepareGit(ctx, target.Git, opts)
	default:
		return nil, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("local preparer does not support target kind %q", target.Kind))
	}
}

func (p *Preparer) materialLimits() material.Limits {
	if p.opts.Limits == (material.Limits{}) {
		return material.DefaultLimits()
	}
	return p.opts.Limits
}

func (p *Preparer) prepareMaterial(target *app.MaterialTarget, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	source := material.New(material.Options{
		Inputs:      append([]string(nil), target.Inputs...),
		Attachments: append([]string(nil), target.Attachments...),
		Stdin:       target.Stdin,
		StdinLabel:  target.StdinLabel,
		Limits:      p.materialLimits(),
	})
	request, err := app.BuildReviewRequest(opts, "", "", "supplied review material", map[string]string{
		"input_mode": "material",
	}, materialInstructions)
	if err != nil {
		return nil, err
	}
	return &app.PreparedTarget{Request: request, Source: source}, nil
}

func (p *Preparer) prepareGit(ctx context.Context, target *app.GitTarget, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	if target.Mode == app.GitModeBase {
		return p.prepareBase(ctx, target, opts)
	}
	mode := gitinput.LocalChanges
	subject := "local working tree changes"
	if target.Mode == app.GitModeStaged {
		mode = gitinput.LocalStaged
		subject = "staged Git changes"
	}
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: p.repoDir(),
		Mode:    mode,
	})
	if err != nil {
		return nil, err
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		return nil, err
	}
	request, err := app.BuildReviewRequest(opts, "", "", subject, map[string]string{
		"input_mode": string(mode),
	}, fmt.Sprintf(gitInstructions, subject))
	if err != nil {
		return nil, err
	}
	if changes.Empty() && len(target.Attachments) == 0 {
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: "no reviewable files changed"}
		return &app.PreparedTarget{Request: request, Source: source, Skip: &skip}, nil
	}
	var input review.InputSource = source
	if opts.RepositoryContext && !changes.Empty() {
		treeFunc := func(ctx context.Context, _ repoctx.ChangeSet) (repoctx.FileTree, error) {
			if target.Mode == app.GitModeStaged {
				return gitinput.NewIndexTree(ctx, p.repoDir())
			}
			return gitinput.NewWorktreeTree(ctx, p.repoDir())
		}
		input = repoctx.Wrap(input, func(ctx context.Context) (repoctx.ChangeSet, error) {
			current, err := source.Changes(ctx)
			if err != nil {
				return repoctx.ChangeSet{}, err
			}
			return repoctx.ChangeSet{Files: current.Files, Diff: current.Diff}, nil
		}, treeFunc)
	}
	wrapped := wrapAttachments(input, target.Attachments, p.materialLimits())
	return &app.PreparedTarget{Request: request, Source: wrapped, ChangedFiles: append([]string(nil), changes.Files...)}, nil
}

func (p *Preparer) prepareBase(ctx context.Context, target *app.GitTarget, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	repoDir, err := gitinput.RepositoryRoot(ctx, p.repoDir())
	if err != nil {
		return nil, err
	}
	baseRef := strings.TrimSpace(target.Base)
	headOID, err := gitinput.ResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		return nil, err
	}
	baseOID, err := gitinput.ResolveCommit(ctx, repoDir, baseRef)
	if err != nil {
		return nil, err
	}
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: repoDir,
		Mode:    gitinput.LocalBranch,
		Base:    baseOID,
		Head:    headOID,
	})
	if err != nil {
		return nil, err
	}
	subject := fmt.Sprintf("local Git changes from %s", baseRef)
	instructions := fmt.Sprintf(gitInstructions, "local Git base changes")
	changes, err := source.Changes(ctx)
	if err != nil {
		return nil, err
	}
	if changes.Empty() && len(target.Attachments) == 0 {
		request, err := app.BuildReviewRequest(opts, "", "", subject, map[string]string{
			"input_mode": "base",
			"base":       baseRef,
		}, instructions)
		if err != nil {
			return nil, err
		}
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: "no reviewable files changed"}
		return &app.PreparedTarget{Request: request, Source: source, Skip: &skip}, nil
	}
	snapshot, err := workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           repoDir,
		HeadOID:             headOID,
		BaseOID:             baseOID,
		TempParent:          p.opts.TempParent,
		ScrubOpenCodeConfig: true,
	})
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = snapshot.Close()
		}
	}()
	commitsBase := baseOID
	if mergeBase, mergeErr := gitinput.MergeBase(ctx, repoDir, baseOID, headOID); mergeErr == nil && mergeBase != "" {
		commitsBase = mergeBase
	}
	var input review.InputSource = source
	if opts.RepositoryContext && !changes.Empty() {
		input = repoctx.Wrap(input, func(ctx context.Context) (repoctx.ChangeSet, error) {
			current, err := source.Changes(ctx)
			if err != nil {
				return repoctx.ChangeSet{}, err
			}
			return repoctx.ChangeSet{Files: current.Files, Diff: current.Diff}, nil
		}, func(ctx context.Context, _ repoctx.ChangeSet) (repoctx.FileTree, error) {
			return gitinput.NewCommitTree(ctx, repoDir, headOID)
		})
	}
	input = repoctx.WrapPinned(input, repoctx.PinnedOptions{
		BaseSHA: commitsBase,
		HeadSHA: headOID,
		Commits: func(ctx context.Context) ([]repoctx.Commit, bool, error) {
			return gitinput.BranchCommits(ctx, repoDir, commitsBase, headOID, 20)
		},
	})
	var wrapped review.InputSource = workspaceSource{base: input, workspace: snapshot.Dir()}
	wrapped = wrapAttachments(wrapped, target.Attachments, p.materialLimits())
	request, err := app.BuildReviewRequest(opts, "", "", subject, map[string]string{
		"input_mode": "base",
		"base":       baseRef,
	}, instructions)
	if err != nil {
		return nil, err
	}
	ok = true
	return &app.PreparedTarget{
		Request:      request,
		Source:       wrapped,
		Snapshot:     snapshot,
		ChangedFiles: append([]string(nil), changes.Files...),
	}, nil
}

func (p *Preparer) repoDir() string {
	if strings.TrimSpace(p.opts.RepoDir) == "" {
		return "."
	}
	return p.opts.RepoDir
}
