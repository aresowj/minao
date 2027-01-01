// Package target implements review target preparation for GitHub change
// targets. It resolves an immutable pull request snapshot, a bounded review
// scope, an optional GitHub publisher, and an optional guarded auto-fix
// grant without importing CLI composition code.
package target

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/brand"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/privacy"
	"github.com/aresowj/minao/internal/input/repoctx"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

const (
	// IntegrationID is the GitHub integration identifier for change targets.
	IntegrationID = "github"
	// DefaultHost is the GitHub host used for CLI compatibility targets.
	DefaultHost = "github.com"

	prInstructions = "Review %s for correctness, security vulnerabilities, regressions, and maintainability. Report only actionable findings with exact locations from the reviewed material and end with the required review verdict line."
)

// Options configures a GitHub target preparer. Client is required and is
// constructed by the caller from trusted configuration. Config, Registry,
// Discovery, and FreshOpenCode select the fix backend. RepoDir and TempParent
// locate the local workspace and private snapshots. Environ and Now are
// explicit host dependencies.
type Options struct {
	Client        *intake.Client
	Config        *provider.Config
	Registry      *provider.Registry
	Discovery     provider.Discovery
	FreshOpenCode bool
	RepoDir       string
	TempParent    string
	Environ       []string
	Exclusions    []string
	Now           func() time.Time
}

// Preparer implements app.TargetPreparer for GitHub change targets.
type Preparer struct {
	opts Options
}

var _ app.TargetPreparer = (*Preparer)(nil)

// NewPreparer returns an instance-owned GitHub target preparer with safe
// defaults for environment, discovery, and clock dependencies.
func NewPreparer(opts Options) *Preparer {
	if opts.Environ == nil {
		opts.Environ = os.Environ()
	}
	envCopy := make([]string, len(opts.Environ))
	copy(envCopy, opts.Environ)
	opts.Environ = envCopy
	if opts.Discovery == nil {
		opts.Discovery = provider.NewOSDiscovery()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Preparer{opts: opts}
}

// NewRequestID returns a trusted request identifier derived from the
// preparer's clock. Callers pass it as PrepareOptions.RequestID.
func (p *Preparer) NewRequestID() string {
	now := time.Now
	if p != nil && p.opts.Now != nil {
		now = p.opts.Now
	}
	return fmt.Sprintf("%s-review-%d", brand.Name, now().UnixNano())
}

// Prepare builds a pinned review request, scope source, optional publisher,
// and optional guarded fix grant for a GitHub change target. Preparation
// never publishes, pushes, or mutates the local repository.
func (p *Preparer) Prepare(ctx context.Context, target app.TargetSpec, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	const op = "github.prepare"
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
	if target.Kind != app.TargetKindChange {
		return nil, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("github preparer does not support target kind %q", target.Kind))
	}
	change := target.Change
	if change.IntegrationID != IntegrationID {
		return nil, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("github preparer does not support integration %q", change.IntegrationID))
	}
	if host := strings.ToLower(strings.TrimSpace(change.Host)); host != DefaultHost {
		return nil, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("github preparer does not support host %q; only %q is supported", change.Host, DefaultHost))
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if p.opts.Client == nil {
		return nil, review.WrapError(review.ClassInternal, op, errors.New("github intake client is not configured"))
	}
	repository, prNumber, err := validateLocator(change)
	if err != nil {
		return nil, err
	}
	if err := validateRequestOptions(opts); err != nil {
		return nil, err
	}

	pr, err := intake.FetchPullRequest(ctx, p.opts.Client, repository, prNumber)
	if err != nil {
		return nil, err
	}
	if pr.Fork || !pr.TrustedHead() {
		return nil, review.WrapError(review.ClassUnsupported, "github.pr",
			errors.New("refusing to review a fork or untrusted PR head"))
	}

	originURL, _ := p.gitRemoteOrigin(ctx, p.repoDir())
	sourceEnv := p.opts.Environ
	if len(sourceEnv) == 0 {
		sourceEnv = nil
	}
	snapshot, err := workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           p.repoDir(),
		HeadOID:             pr.HeadSHA,
		BaseOID:             pr.BaseSHA,
		OriginURL:           safeOriginURL(originURL),
		PushToken:           p.pushToken(),
		TempParent:          p.opts.TempParent,
		SourceEnv:           sourceEnv,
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

	grant, extraLimitations, err := p.prepareFix(ctx, snapshot, pr, change, opts)
	if err != nil {
		return nil, err
	}

	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{
		TrustedExclusions: p.inputExclusions(),
	})
	if err != nil {
		return nil, err
	}
	scope, err := resolver.Resolve(ctx, gitinput.ScopeRequest{
		HeadSHA:  pr.HeadSHA,
		BaseSHA:  pr.BaseSHA,
		BaseName: pr.BaseRef,
		Event:    gitinput.EventManual,
	})
	if err != nil {
		return nil, err
	}
	if scope.Skip {
		_ = snapshot.Close()
		ok = true
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: scope.Reason}
		return &app.PreparedTarget{Skip: &skip}, nil
	}
	subject := fmt.Sprintf("pull request #%d", pr.Number)
	title, titleRedacted := privacy.RedactContent(pr.Title)
	if titleRedacted {
		extraLimitations = append(extraLimitations, "redacted sensitive content in pull request title")
	}
	source := review.InputSource(scopeSource{
		scope:       scope,
		workspace:   snapshot.Dir(),
		limitations: extraLimitations,
	})
	if opts.RepositoryContext && !scope.Changes.Empty() {
		source = repoctx.Wrap(source, p.inputExclusions(), scope.Changes.Files, func(ctx context.Context) (repoctx.FileTree, error) {
			return gitinput.NewCommitTree(ctx, snapshot.Dir(), scope.HeadSHA)
		})
	}
	request, err := app.BuildReviewRequest(opts, repository, title, subject, map[string]string{
		"input_mode": "pr",
		"pr_number":  strconv.Itoa(pr.Number),
	}, fmt.Sprintf(prInstructions, subject))
	if err != nil {
		return nil, err
	}

	var publisher review.Publisher
	if opts.Publish {
		pub, err := newPublisher(publish.PublisherOptions{
			Client:          p.opts.Client,
			Repository:      pr.Repository,
			PRNumber:        pr.Number,
			ExpectedHeadSHA: pr.HeadSHA,
			ApprovalPolicy:  publish.ApprovalPolicy(opts.ApprovalPolicy),
			Reviewers:       append([]string(nil), opts.Reviewers...),
			Trigger:         "manual",
			Actor:           p.env("GITHUB_ACTOR"),
		})
		if err != nil {
			return nil, err
		}
		publisher = pub
	}
	ok = true
	return &app.PreparedTarget{
		Request:   request,
		Source:    source,
		Publisher: publisher,
		Snapshot:  snapshot,
		FixGrant:  grant,
	}, nil
}

func validateLocator(change *app.ChangeTarget) (string, int, error) {
	const op = "github.locator"
	if _, err := intake.RepositoryPath(change.Project); err != nil {
		return "", 0, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	prNumber, err := strconv.Atoi(change.ChangeID)
	if err != nil || prNumber <= 0 || strconv.Itoa(prNumber) != change.ChangeID {
		return "", 0, review.WrapError(review.ClassInvalidRequest, op,
			errors.New("change_id must be a positive decimal pull request number"))
	}
	return change.Project, prNumber, nil
}

func validateRequestOptions(opts app.PrepareOptions) error {
	const op = "github.options"
	if len(opts.Reviewers) > 0 && !opts.Publish {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("reviewers require authorized publication"))
	}
	if len(opts.Reviewers) > 0 {
		if _, err := publish.ParseReviewers(opts.Reviewers); err != nil {
			return review.WrapError(review.ClassInvalidRequest, op, err)
		}
	}
	if strings.TrimSpace(opts.ApprovalPolicy) != "" && !opts.Publish {
		return review.WrapError(review.ClassInvalidRequest, op,
			errors.New("approval policy requires authorized publication"))
	}
	if _, err := publish.NormalizeApprovalPolicy(opts.ApprovalPolicy); err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, err)
	}
	return nil
}

func (p *Preparer) prepareFix(ctx context.Context, snapshot *workspace.Snapshot, pr intake.PullRequest, change *app.ChangeTarget, opts app.PrepareOptions) (policy.FixGrant, []string, error) {
	if !opts.Fix {
		return policy.FixGrant{}, nil, nil
	}
	const op = "github.fix"
	cfg := p.opts.Config
	if cfg == nil {
		return policy.FixGrant{}, nil, review.WrapError(review.ClassUnavailable, op, errors.New("provider configuration is not configured"))
	}
	selection, err := cfg.Resolve(ctx, provider.Settings{}, p.opts.Discovery, provider.CheckOptions{FreshOpenCode: p.opts.FreshOpenCode})
	if err != nil {
		return policy.FixGrant{}, nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	reg := p.opts.Registry
	if reg == nil {
		reg = cfg.Registry
	}
	if reg == nil {
		return policy.FixGrant{}, nil, review.WrapError(review.ClassUnavailable, op, errors.New("provider registry is not configured"))
	}
	rp, err := reg.ValidateProvider(selection.Provider)
	if err != nil {
		return policy.FixGrant{}, nil, review.WrapError(review.ClassUnavailable, op, err)
	}
	backendID := rp.HarnessName
	if !policy.BackendFixCapable(backendID) {
		return policy.FixGrant{}, nil, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("backend %q does not support auto-fix", backendID))
	}
	grant, err := workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
		RepoDir:  snapshot.Dir(),
		ChangeID: change.ChangeID,
		FetchMetadata: func(context.Context) (policy.ChangeMetadata, error) {
			return policy.ChangeMetadata{
				HeadRefName:       pr.HeadRef,
				BaseRefName:       pr.BaseRef,
				HeadRefOID:        pr.HeadSHA,
				IsCrossRepository: pr.Fork,
			}, nil
		},
	})
	if err != nil {
		return policy.FixGrant{}, nil, err
	}
	if grant.AllowFix {
		grant, err = snapshot.EnableFix(ctx, workspace.FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  backendID,
			Grant:      grant,
		})
		if err != nil {
			return policy.FixGrant{}, nil, err
		}
	}
	if grant.AllowFix && snapshot.FixEnabled() {
		return grant, nil, nil
	}
	reason := strings.TrimSpace(snapshot.DenyReason())
	if reason == "" {
		if strings.TrimSpace(grant.DenyReason) != "" {
			reason = grant.DenyReason
		} else if grant.Reason != "" {
			reason = string(grant.Reason)
		} else {
			reason = "auto-fix was not authorized for this target"
		}
	}
	return policy.FixGrant{}, []string{"auto-fix disabled: " + reason}, nil
}

func (p *Preparer) inputExclusions() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(values []string) {
		for _, value := range values {
			if seen[value] {
				continue
			}
			seen[value] = true
			out = append(out, value)
		}
	}
	if p.opts.Config != nil {
		add(p.opts.Config.InputExclusions())
	}
	add(p.opts.Exclusions)
	return out
}

func (p *Preparer) repoDir() string {
	if strings.TrimSpace(p.opts.RepoDir) == "" {
		return "."
	}
	return p.opts.RepoDir
}

func (p *Preparer) env(name string) string {
	value := ""
	for _, entry := range p.opts.Environ {
		key, val, ok := strings.Cut(entry, "=")
		if ok && key == name {
			value = val
		}
	}
	return value
}

func (p *Preparer) firstEnv(names ...string) string {
	for _, name := range names {
		if value := p.env(name); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (p *Preparer) pushToken() string {
	return strings.TrimSpace(p.firstEnv("MINAO_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"))
}
