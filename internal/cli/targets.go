package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/integration/github/intake"
	githubtarget "github.com/aresowj/minao/internal/integration/github/target"
	"github.com/aresowj/minao/internal/integration/local"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

// lazyTargetPreparer defers construction of an adapter until it is selected.
// Local reviews therefore do not parse GitHub host configuration or create a
// GitHub client.
type lazyTargetPreparer struct {
	once  sync.Once
	build func() (app.TargetPreparer, error)
	inner app.TargetPreparer
	err   error
}

func (p *lazyTargetPreparer) resolve() (app.TargetPreparer, error) {
	p.once.Do(func() {
		p.inner, p.err = p.build()
	})
	if p.err != nil {
		return nil, p.err
	}
	return p.inner, nil
}

func (p *lazyTargetPreparer) Prepare(ctx context.Context, target app.TargetSpec, opts app.PrepareOptions) (*app.PreparedTarget, error) {
	inner, err := p.resolve()
	if err != nil {
		return nil, err
	}
	return inner.Prepare(ctx, target, opts)
}

func (p *lazyTargetPreparer) ResolveProject(ctx context.Context, explicit string) (string, error) {
	inner, err := p.resolve()
	if err != nil {
		return "", err
	}
	resolver, ok := inner.(app.TargetProjectResolver)
	if !ok {
		return "", review.WrapError(review.ClassUnsupported, "cli.target",
			errors.New("selected target preparer cannot resolve a default project"))
	}
	return resolver.ResolveProject(ctx, explicit)
}

// targetCatalog registers the compiled-in local and GitHub target preparers.
// An injected catalog replaces the compiled-in definitions.
func (a *App) targetCatalog(cfg provider.Config, reg *provider.Registry, bs backendSettings) (*app.TargetCatalog, error) {
	if a.opts.TargetCatalog != nil {
		return a.opts.TargetCatalog, nil
	}
	localPreparer := local.NewPreparer(local.Options{
		RepoDir:    a.WorkDir(),
		TempParent: a.opts.TempParent,
	})
	githubPreparer := &lazyTargetPreparer{
		build: func() (app.TargetPreparer, error) {
			return a.githubTargetPreparer(cfg, reg, bs)
		},
	}
	catalog, err := app.NewTargetCatalog(
		app.TargetDefinition{
			IntegrationID: app.LocalIntegrationID,
			Kind:          app.TargetKindMaterial,
			Preparer:      localPreparer,
		},
		app.TargetDefinition{
			IntegrationID: app.LocalIntegrationID,
			Kind:          app.TargetKindGit,
			Preparer:      localPreparer,
		},
		app.TargetDefinition{
			IntegrationID: githubtarget.IntegrationID,
			Kind:          app.TargetKindChange,
			Preparer:      githubPreparer,
		},
	)
	if err != nil {
		return nil, review.WrapError(review.ClassInternal, "cli.target", err)
	}
	return catalog, nil
}

func (a *App) githubTargetPreparer(cfg provider.Config, reg *provider.Registry, bs backendSettings) (*githubtarget.Preparer, error) {
	client, err := a.githubClient()
	if err != nil {
		return nil, err
	}
	return githubtarget.NewPreparer(githubtarget.Options{
		Client:        client,
		Config:        &cfg,
		Registry:      reg,
		Discovery:     a.Discovery(),
		FreshOpenCode: bs.freshOpenCode,
		RepoDir:       a.WorkDir(),
		TempParent:    a.opts.TempParent,
		Environ:       a.environ(),
		Now:           a.now,
	}), nil
}

// targetSpecForReview converts parsed CLI flags into the validated target
// contract dispatched through the target catalog. --pr is the compatibility
// spelling for a GitHub change target; --change carries an opaque adapter-owned
// change locator.
func (a *App) targetSpecForReview(ctx context.Context, catalog *app.TargetCatalog, opts ReviewOptions) (app.TargetSpec, error) {
	switch {
	case opts.PRSet:
		repository := strings.TrimSpace(opts.Repo)
		if repository == "" {
			preparer, err := catalog.LookupKey(githubtarget.IntegrationID, app.TargetKindChange)
			if err != nil {
				return app.TargetSpec{}, err
			}
			resolver, ok := preparer.(app.TargetProjectResolver)
			if !ok {
				return app.TargetSpec{}, review.WrapError(review.ClassInvalidRequest, "cli.target",
					errors.New("--pr requires --repo for the selected GitHub target preparer"))
			}
			repository, err = resolver.ResolveProject(ctx, "")
			if err != nil {
				return app.TargetSpec{}, err
			}
		}
		return app.TargetSpec{
			Kind: app.TargetKindChange,
			Change: &app.ChangeTarget{
				IntegrationID: githubtarget.IntegrationID,
				Host:          githubtarget.DefaultHost,
				Project:       repository,
				ChangeID:      strconv.Itoa(opts.PR),
			},
		}, nil
	case opts.Change != "":
		return app.TargetSpec{
			Kind: app.TargetKindChange,
			Change: &app.ChangeTarget{
				IntegrationID: opts.Integration,
				Host:          targetHostForIntegration(opts.Integration),
				Project:       opts.Repo,
				ChangeID:      opts.Change,
			},
		}, nil
	case opts.BaseSet:
		return app.TargetSpec{
			Kind: app.TargetKindGit,
			Git: &app.GitTarget{
				Mode:        app.GitModeBase,
				Base:        opts.Base,
				Attachments: append([]string(nil), opts.Attachments...),
			},
		}, nil
	case opts.Changes:
		return app.TargetSpec{
			Kind: app.TargetKindGit,
			Git: &app.GitTarget{
				Mode:        app.GitModeChanges,
				Attachments: append([]string(nil), opts.Attachments...),
			},
		}, nil
	case opts.Staged:
		return app.TargetSpec{
			Kind: app.TargetKindGit,
			Git: &app.GitTarget{
				Mode:        app.GitModeStaged,
				Attachments: append([]string(nil), opts.Attachments...),
			},
		}, nil
	default:
		return app.TargetSpec{
			Kind: app.TargetKindMaterial,
			Material: &app.MaterialTarget{
				Inputs:      append([]string(nil), opts.Inputs...),
				Attachments: append([]string(nil), opts.Attachments...),
				Stdin:       a.Stdin(),
			},
		}, nil
	}
}

// targetHostForIntegration supplies the trusted host portion of a generic
// change locator. Built-in adapters pin their configured host; injected
// adapters receive a stable placeholder derived from the integration ID (or
// localhost when the ID is not hostname-shaped) and remain responsible for
// validating their own trusted endpoint configuration.
func targetHostForIntegration(integrationID string) string {
	if integrationID == githubtarget.IntegrationID {
		return githubtarget.DefaultHost
	}
	if validHostnameForTarget(integrationID) {
		return integrationID
	}
	return "localhost"
}

func validHostnameForTarget(value string) bool {
	if value == "" || len(value) > 253 {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		start, end := label[0], label[len(label)-1]
		if !isASCIIAlnumForTarget(start) || !isASCIIAlnumForTarget(end) {
			return false
		}
		for i := 0; i < len(label); i++ {
			if !isASCIIAlnumForTarget(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlnumForTarget(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func (a *App) githubClient() (*intake.Client, error) {
	baseURL := strings.TrimSpace(a.firstEnv("MINAO_GITHUB_API_URL", "GITHUB_API_URL"))
	token := strings.TrimSpace(a.firstEnv("MINAO_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"))
	client, err := intake.NewClient(intake.ClientOptions{
		BaseURL:    baseURL,
		Token:      token,
		HTTPClient: a.opts.HTTPClient,
	})
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "cli.github", err)
	}
	return client, nil
}

func (a *App) newRequestID() string {
	return fmt.Sprintf("%s-review-%d", brand.Name, a.now().UnixNano())
}

func reviewTargetUsage() string {
	return `Usage:
  minao review <file|dir|-> [inputs...] [flags]
  minao review --changes [flags]
  minao review --staged [flags]
  minao review --base <rev> [flags]
  minao review --pr <number> [flags]
  minao review --integration <id> --change <id> --repo <project> [flags]

Review files, directories, stdin, local Git changes, or a validated change target.
Flags may appear before or after positional inputs. Defaults to read-only,
nonpublishing, one selected backend.

Input flags:
  --changes            Review staged, unstaged, and untracked local changes.
  --staged             Review only the staged index.
  --base <rev>         Review changes from the merge-base with <rev> to HEAD.
  --pr <number>        Review a trusted same-repository GitHub PR head.
  --integration <id>   Compiled-in target integration for --change.
  --change <id>        Opaque adapter-owned change ID; requires --integration and --repo.
  --attach <path>      Attach an image (PNG/JPEG/WebP); repeatable.
  -                    Read review material from stdin (positional).

Review flags:
  --instructions <text>  Trusted subject-specific review intent.
  --focus <text>         Trusted emphasis for the review.
  --profile <name>       Trusted named review profile from configuration.
  --provider <name>      Explicit provider selection (no fallback).
  --backend <id>         Require a specific backend adapter.
  --model <id>           Explicit model selection (no fallback).
  --effort <value>       Model effort override.
  --format json|markdown Output format (default markdown).
  --dry-run              Print a safe preview; no model call, auth, or setup.
  --repo <project>       Repository owner/name for --pr or adapter project for --change.
  --publish              Explicitly publish a change target review and status comment.
  --reviewer <@user|@org/team> Explicit human reviewer; repeatable; requires --publish.
  --fix                  Request guarded auto-fix on a validated change target.
  --help, -h             Show this help.

Exit codes: 0 clean/nonblocking or skip, 1 blocking verdict, 2 invalid,
3 execution/integration failure, 4 unavailable capability.
`
}
