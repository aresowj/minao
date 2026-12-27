package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/engine"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
	"github.com/aresowj/minao/internal/workspace"
)

type runFix struct {
	state    fixState
	snapshot *workspace.Snapshot
}

type preparedReview struct {
	source    review.InputSource
	request   review.ReviewRequest
	publisher *cliPublisher
	fix       runFix
	skip      *review.ReviewResult
	closeFn   func()
}

func (p *preparedReview) close() {
	if p != nil && p.closeFn != nil {
		p.closeFn()
	}
}

func runReview(ctx context.Context, app *App, args []string) int {
	opts, err := parseReviewArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), reviewUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if err := opts.Validate(); err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if err := validateExplicitFixBackend(opts); err != nil {
		app.fail(err)
		return exitForError(err)
	}
	bs, err := app.backendSettings()
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	cfg, err := app.loadConfig(provider.Settings{
		Provider: opts.Provider,
		Profile:  opts.Profile,
		Model:    opts.Model,
		Effort:   opts.Effort,
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	profile, err := cfg.ActiveProfile()
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	reg, err := effectiveRegistry(cfg)
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	prepared, err := app.prepareReview(ctx, cfg, reg, opts, bs)
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	defer prepared.close()
	if prepared.skip != nil {
		if err := renderReviewResult(app.Stdout(), *prepared.skip, opts.Format); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return ExitSuccess
	}
	observer := &progressObserver{w: app.Stderr(), redactor: rt.NewRedactor()}
	selection := backendSelection{
		Provider:         cfg.Settings.Provider,
		Model:            cfg.Settings.Model,
		RequestedBackend: opts.Backend,
	}
	promptOptions := engine.PromptOptions{
		ProjectInstructions: cfg.ProjectInstructions,
		Focus:               combinePromptFocus(profile, opts.Focus),
	}
	if profile != nil {
		promptOptions.Criteria = profile.Criteria
	}
	profileName := ""
	if profile != nil {
		profileName = strings.TrimSpace(cfg.Settings.Profile)
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   app.Discovery(),
		Source:      prepared.source,
		BackendFor:  app.backendFactory(cfg, reg, selection, prepared.fix.state, bs),
		Publisher:   prepared.publisher,
		Diagnostics: app.Stderr(),
		Observer:    observer,
		Profile:     profile,
		ProfileName: profileName,
		Prompt:      promptOptions,
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	repoProvider, repoModel := cfg.RepoOverride()
	runOpts := engine.RunOptions{
		ExplicitProvider: opts.Provider,
		ExplicitModel:    opts.Model,
		RepoProvider:     repoProvider,
		RepoModel:        repoModel,
		Profile:          profile,
		ProfileName:      profileName,
		DryRun:           opts.DryRun,
		AuthorizePublish: opts.Publish,
		AutoFix:          prepared.fix.state.enabled,
		FixAuthorized:    prepared.fix.state.enabled,
		FixGrant:         prepared.fix.state.grant,
	}
	outcome, runErr := eng.Run(ctx, prepared.request, runOpts, observer)
	if runErr == nil && opts.DryRun && outcome.Preview != nil {
		if err := renderPreview(app.Stdout(), *outcome.Preview, opts.Format); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return ExitSuccess
	}
	exit := exitForOutcome(outcome, runErr)
	if outcome.Result.Status == review.StatusCompleted || outcome.Result.Status == review.StatusSkipped {
		if err := renderReviewResult(app.Stdout(), outcome.Result, opts.Format); err != nil {
			app.fail(err)
			return ExitExecution
		}
	}
	if runErr != nil {
		app.fail(runErr)
		return exit
	}
	if prepared.fix.snapshot != nil && prepared.fix.state.enabled && !opts.DryRun &&
		outcome.Result.Status == review.StatusCompleted {
		changes, changesErr := prepared.fix.snapshot.Changes(ctx)
		if changesErr == nil && !changes.Empty() {
			if err := prepared.fix.snapshot.Push(ctx); err != nil {
				app.fail(err)
				return ExitExecution
			}
		}
	}
	return exit
}

func (a *App) prepareReview(ctx context.Context, cfg provider.Config, reg *provider.Registry, opts ReviewOptions, bs backendSettings) (*preparedReview, error) {
	switch {
	case opts.PRSet:
		return a.preparePullRequest(ctx, cfg, reg, opts, bs)
	case opts.BaseSet:
		return a.prepareBaseReview(ctx, opts)
	case opts.Changes:
		return a.prepareLocalSource(ctx, opts, gitinput.LocalChanges, "local working tree changes")
	case opts.Staged:
		return a.prepareLocalSource(ctx, opts, gitinput.LocalStaged, "staged Git changes")
	default:
		return a.prepareMaterialReview(ctx, opts)
	}
}

func (a *App) prepareMaterialReview(ctx context.Context, opts ReviewOptions) (*preparedReview, error) {
	source := material.New(material.Options{
		Inputs:      append([]string(nil), opts.Inputs...),
		Attachments: append([]string(nil), opts.Attachments...),
		Stdin:       a.Stdin(),
		Limits:      material.DefaultLimits(),
	})
	subject := "supplied review material"
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": "material",
	})
	if err != nil {
		return nil, err
	}
	_ = ctx
	return &preparedReview{source: source, request: request, closeFn: func() {}}, nil
}

func (a *App) prepareLocalSource(ctx context.Context, opts ReviewOptions, mode gitinput.LocalMode, subject string) (*preparedReview, error) {
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: a.WorkDir(),
		Mode:    mode,
	})
	if err != nil {
		return nil, err
	}
	var wrapped review.InputSource = source
	wrapped = wrapAttachments(wrapped, opts.Attachments)
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": string(mode),
	})
	if err != nil {
		return nil, err
	}
	_ = ctx
	return &preparedReview{source: wrapped, request: request, closeFn: func() {}}, nil
}

func (a *App) prepareBaseReview(ctx context.Context, opts ReviewOptions) (*preparedReview, error) {
	repoDir := a.WorkDir()
	headOID, err := gitinput.ResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		return nil, err
	}
	baseOID, err := gitinput.ResolveCommit(ctx, repoDir, opts.Base)
	if err != nil {
		return nil, err
	}
	snapshot, err := workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           repoDir,
		HeadOID:             headOID,
		BaseOID:             baseOID,
		TempParent:          a.opts.TempParent,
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
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: repoDir,
		Mode:    gitinput.LocalBranch,
		Base:    baseOID,
		Head:    headOID,
	})
	if err != nil {
		return nil, err
	}
	var wrapped review.InputSource = workspaceSource{base: source, workspace: snapshot.Dir()}
	wrapped = wrapAttachments(wrapped, opts.Attachments)
	subject := fmt.Sprintf("local Git changes from %s", opts.Base)
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": "base",
		"base":       opts.Base,
	})
	if err != nil {
		return nil, err
	}
	ok = true
	return &preparedReview{
		source:  wrapped,
		request: request,
		closeFn: func() { _ = snapshot.Close() },
	}, nil
}

func (a *App) preparePullRequest(ctx context.Context, cfg provider.Config, reg *provider.Registry, opts ReviewOptions, bs backendSettings) (*preparedReview, error) {
	client, err := a.githubClient()
	if err != nil {
		return nil, err
	}
	repository, err := a.resolveRepository(ctx, opts.Repo)
	if err != nil {
		return nil, err
	}
	pr, err := intake.FetchPullRequest(ctx, client, repository, opts.PR)
	if err != nil {
		return nil, err
	}
	if pr.Fork || !pr.TrustedHead() {
		return nil, review.WrapError(review.ClassUnsupported, "cli.pr",
			errors.New("refusing to review a fork or untrusted PR head"))
	}
	originURL, _ := gitRemoteOrigin(ctx, a.WorkDir())
	snapshot, err := workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           a.WorkDir(),
		HeadOID:             pr.HeadSHA,
		BaseOID:             pr.BaseSHA,
		OriginURL:           safeOriginURL(originURL),
		PushToken:           strings.TrimSpace(a.firstEnv("MINAO_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN")),
		TempParent:          a.opts.TempParent,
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
	fix := runFix{snapshot: snapshot}
	var extraLimitations []string
	if opts.Fix {
		if err := validateExplicitFixBackend(opts); err != nil {
			return nil, err
		}
		selection, err := cfg.Resolve(ctx, provider.Settings{}, a.Discovery(), provider.CheckOptions{FreshOpenCode: bs.freshOpenCode})
		if err != nil {
			return nil, review.WrapError(review.ClassUnavailable, "cli.fix", err)
		}
		rp, err := reg.ValidateProvider(selection.Provider)
		if err != nil {
			return nil, review.WrapError(review.ClassUnavailable, "cli.fix", err)
		}
		backendID := rp.HarnessName
		if err := validateFixBackend(backendID); err != nil {
			return nil, err
		}
		grant, err := workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
			RepoDir:  snapshot.Dir(),
			PRNumber: strconv.Itoa(pr.Number),
			FetchMetadata: func(context.Context) (policy.PullRequestMetadata, error) {
				return policy.PullRequestMetadata{
					HeadRefName:       pr.HeadRef,
					BaseRefName:       pr.BaseRef,
					HeadRefOID:        pr.HeadSHA,
					IsCrossRepository: pr.Fork,
				}, nil
			},
		})
		if err != nil {
			return nil, err
		}
		if grant.AllowFix {
			grant, err = snapshot.EnableFix(ctx, workspace.FixRequest{
				Requested:  true,
				Authorized: true,
				BackendID:  backendID,
				Grant:      grant,
			})
			if err != nil {
				return nil, err
			}
		}
		if grant.AllowFix && snapshot.FixEnabled() {
			fix.state = fixState{enabled: true, grant: grant}
		} else {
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
			extraLimitations = append(extraLimitations, "auto-fix disabled: "+reason)
		}
	}
	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{})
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
		ok = true
		_ = snapshot.Close()
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: scope.Reason}
		return &preparedReview{skip: &skip, closeFn: func() {}}, nil
	}
	source := review.InputSource(scopeSource{
		scope:       scope,
		workspace:   snapshot.Dir(),
		limitations: extraLimitations,
	})
	subject := fmt.Sprintf("pull request #%d", pr.Number)
	request, err := a.buildRequest(opts, repository, pr.Title, subject, map[string]string{
		"input_mode": "pr",
		"pr_number":  strconv.Itoa(pr.Number),
	})
	if err != nil {
		return nil, err
	}
	var pub *cliPublisher
	if opts.Publish {
		pub, err = newCLIPublisher(publish.PublisherOptions{
			Client:          client,
			Repository:      pr.Repository,
			PRNumber:        pr.Number,
			ExpectedHeadSHA: pr.HeadSHA,
			Reviewers:       append([]string(nil), opts.Reviewers...),
			Trigger:         "manual",
			Actor:           a.Getenv("GITHUB_ACTOR"),
		})
		if err != nil {
			return nil, err
		}
	}
	ok = true
	return &preparedReview{
		source:    source,
		request:   request,
		publisher: pub,
		fix:       fix,
		closeFn:   func() { _ = snapshot.Close() },
	}, nil
}

func validateExplicitFixBackend(opts ReviewOptions) error {
	if !opts.Fix {
		return nil
	}
	backendID := strings.TrimSpace(opts.Backend)
	if backendID == "" {
		return nil
	}
	return validateFixBackend(backendID)
}

func validateFixBackend(backendID string) error {
	if !policy.BackendFixCapable(backendID) {
		return review.WrapError(review.ClassUnsupported, "cli.fix",
			fmt.Errorf("backend %q does not support auto-fix", backendID))
	}
	return nil
}

func (a *App) buildRequest(opts ReviewOptions, repository, title, subject string, metadata map[string]string) (review.ReviewRequest, error) {
	instructions := strings.TrimSpace(opts.Instructions)
	if !opts.InstructionsSet {
		instructions = defaultReviewInstructions(opts, subject)
	}
	request := review.ReviewRequest{
		ID:           fmt.Sprintf("%s-review-%d", brand.Name, a.now().UnixNano()),
		Repository:   repository,
		Subject:      subject,
		Title:        title,
		Instructions: instructions,
		Metadata:     metadata,
	}
	if err := request.Validate(); err != nil {
		return review.ReviewRequest{}, review.WrapError(review.ClassInvalidRequest, "cli.request", err)
	}
	return request, nil
}

func combinePromptFocus(profile *provider.ResolvedProfile, cliFocus string) string {
	var parts []string
	if profile != nil {
		if focused := strings.TrimSpace(profile.Focus); focused != "" {
			parts = append(parts, focused)
		}
	}
	if focused := strings.TrimSpace(cliFocus); focused != "" {
		parts = append(parts, focused)
	}
	return strings.Join(parts, "\n\n")
}

func defaultReviewInstructions(opts ReviewOptions, subject string) string {
	switch {
	case opts.PRSet:
		return fmt.Sprintf("Review %s for correctness, security vulnerabilities, regressions, and maintainability. Report only actionable findings with exact locations from the reviewed material and end with the required review verdict line.", subject)
	case opts.Changes || opts.Staged || opts.BaseSet:
		return fmt.Sprintf("Review %s for correctness, security vulnerabilities, regressions, and maintainability. Focus on the changed lines and their impact, report only actionable findings with exact locations, and end with the required review verdict line.", subject)
	default:
		return "Review the supplied material for correctness, security risks, unclear assumptions, and actionable defects. Report only findings supported by the material with exact locations and end with the required review verdict line."
	}
}

func (a *App) now() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now()
	}
	return time.Now()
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

func (a *App) resolveRepository(ctx context.Context, explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		if _, err := intake.RepositoryPath(explicit); err != nil {
			return "", review.WrapError(review.ClassInvalidRequest, "cli.github", err)
		}
		return strings.TrimSpace(explicit), nil
	}
	if envRepo := strings.TrimSpace(a.Getenv("GITHUB_REPOSITORY")); envRepo != "" {
		if _, err := intake.RepositoryPath(envRepo); err != nil {
			return "", review.WrapError(review.ClassInvalidRequest, "cli.github", err)
		}
		return envRepo, nil
	}
	remote, err := gitRemoteOrigin(ctx, a.WorkDir())
	if err == nil {
		if repo, ok := repositoryFromRemote(remote); ok {
			return repo, nil
		}
	}
	return "", review.WrapError(review.ClassInvalidRequest, "cli.github",
		errors.New("--pr requires --repo, GITHUB_REPOSITORY, or a GitHub origin remote"))
}

func gitRemoteOrigin(ctx context.Context, repoDir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "remote", "get-url", "origin")
	env := rt.BaseEnvironment(os.Environ())
	cmd.Env = append(env, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func safeOriginURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.User != nil || parsed.Scheme == "" || parsed.Host == "" {
			return ""
		}
	}
	return trimmed
}

func repositoryFromRemote(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	var path string
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil || parsed.User != nil {
			return "", false
		}
		path = strings.Trim(parsed.Path, "/")
		if parsed.Hostname() != "github.com" {
			return "", false
		}
	} else if idx := strings.IndexByte(trimmed, ':'); idx > 0 && strings.Contains(trimmed[:idx], "github.com") {
		hostPart := trimmed[:idx]
		if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		if hostPart != "github.com" {
			return "", false
		}
		path = strings.Trim(trimmed[idx+1:], "/")
	} else {
		return "", false
	}
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return "", false
	}
	repo := parts[len(parts)-2] + "/" + parts[len(parts)-1]
	if _, err := intake.RepositoryPath(repo); err != nil {
		return "", false
	}
	return repo, true
}

type workspaceSource struct {
	base      review.InputSource
	workspace string
}

func (s workspaceSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Workspace = s.workspace
	return collected, nil
}

type attachmentSource struct {
	base      review.InputSource
	collector *material.Collector
}

func wrapAttachments(base review.InputSource, attachments []string) review.InputSource {
	if len(attachments) == 0 {
		return base
	}
	return attachmentSource{
		base:      base,
		collector: material.New(material.Options{Attachments: append([]string(nil), attachments...), Limits: material.DefaultLimits()}),
	}
}

func (s attachmentSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	extra, err := s.collector.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Attachments = append(collected.Attachments, extra.Attachments...)
	collected.Limitations = append(collected.Limitations, extra.Limitations...)
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "cli.attach", err)
	}
	return collected, nil
}

type scopeSource struct {
	scope       gitinput.ScopeResult
	workspace   string
	limitations []string
}

func (s scopeSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	if err := ctx.Err(); err != nil {
		return review.ReviewContext{}, sourceContextError("cli.scope", err)
	}
	collected := changesContext(s.scope.Changes)
	collected.Workspace = s.workspace
	collected.Git = &review.GitScope{
		BaseSHA: s.scope.BaseSHA,
		HeadSHA: s.scope.HeadSHA,
	}
	collected.Limitations = append(collected.Limitations, s.limitations...)
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return collected, nil
}

func changesContext(changes gitinput.ChangeSet) review.ReviewContext {
	files := "(no reviewable changes)"
	if len(changes.Files) > 0 {
		files = strings.Join(changes.Files, "\n")
	}
	collected := review.ReviewContext{}
	collected.Text = append(collected.Text, review.LabeledText{Label: "git:changed-files", Text: files})
	if changes.Stat != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: changes.Stat})
	}
	if changes.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: changes.Diff})
	}
	return collected
}

func sourceContextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}

type cliPublisher struct {
	pub       *publish.Publisher
	outcome   publish.PublishOutcome
	published bool
}

func newCLIPublisher(opts publish.PublisherOptions) (*cliPublisher, error) {
	pub, err := publish.NewPublisher(opts)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "cli.publish", err)
	}
	return &cliPublisher{pub: pub}, nil
}

func (p *cliPublisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	p.pub.SetMetadata(metadataForResult(result))
	outcome, err := p.pub.PublishWithOutcome(ctx, request, result)
	p.outcome = outcome
	p.published = outcome.ReviewSubmitted || outcome.StatusUpdated
	return err
}

func metadataForResult(result review.ReviewResult) publish.RunMetadata {
	var meta publish.RunMetadata
	for i := len(result.Attempts) - 1; i >= 0; i-- {
		attempt := result.Attempts[i]
		if attempt.Backend == "" && attempt.Model.ID == "" && attempt.Model.Provider == "" && attempt.Model.Effort == "" {
			continue
		}
		meta = publish.RunMetadata{
			Provider: attempt.Model.Provider,
			Harness:  attempt.Backend,
			Model:    attempt.Model.ID,
			Effort:   attempt.Model.Effort,
		}
		break
	}
	return meta
}

type progressObserver struct {
	w        io.Writer
	redactor *rt.Redactor
	mu       sync.Mutex
}

func (o *progressObserver) Observe(progress review.Progress) {
	if o == nil || o.w == nil {
		return
	}
	line := strings.TrimSpace(progress.Stage)
	if message := strings.TrimSpace(progress.Message); message != "" {
		if line == "" {
			line = message
		} else {
			line += ": " + message
		}
	}
	if line == "" {
		return
	}
	if o.redactor != nil {
		line = o.redactor.Redact(line)
	}
	line = strings.ReplaceAll(line, "\r", " ")
	line = strings.ReplaceAll(line, "\n", " ")
	if len(line) > 512 {
		line = line[:509] + "..."
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(o.w, "%s: %s\n", brand.Name, line)
}

func renderReviewResult(w io.Writer, result review.ReviewResult, format output.Format) error {
	return output.Render(w, result, format, output.RenderOptions{Redactor: rt.NewRedactor()})
}

func renderPreview(w io.Writer, preview engine.Preview, format output.Format) error {
	if format == output.FormatJSON {
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(preview); err != nil {
			return review.WrapError(review.ClassInternal, "cli.preview", err)
		}
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s Dry Run\n\n", brand.DisplayName)
	fmt.Fprintf(&b, "- **Provider / Harness / Model / Effort:** `%s` / `%s` / `%s` / `%s`\n",
		preview.Provider, preview.Harness, preview.Model, preview.Effort)
	fmt.Fprintf(&b, "- **Backend:** `%s`\n", preview.Backend)
	fmt.Fprintf(&b, "- **Timeout:** %ds\n", preview.TimeoutSeconds)
	fmt.Fprintf(&b, "- **Auto-fix:** %t\n", preview.AutoFix)
	fmt.Fprintf(&b, "- **Prompt:** %d bytes (SHA-256 `%s`)\n", preview.PromptBytes, preview.PromptSHA256)
	fmt.Fprintf(&b, "- **Instruction bytes:** %d\n", preview.InstructionsBytes)
	if preview.PromptFile != "" {
		fmt.Fprintf(&b, "- **Prompt asset:** `%s`\n", preview.PromptFile)
	}
	b.WriteString("\n## Input\n\n")
	for _, block := range preview.Input.Text {
		fmt.Fprintf(&b, "- `%s` (%d bytes)\n", markdownCell(block.Label), block.Bytes)
	}
	for _, attachment := range preview.Input.Attachments {
		fmt.Fprintf(&b, "- attachment `%s` (%s, %d bytes)\n", markdownCell(attachment.Name), attachment.MediaType, attachment.SizeBytes)
	}
	if preview.Input.Git != nil {
		fmt.Fprintf(&b, "- Git base `%s`, head `%s`\n", preview.Input.Git.BaseSHA, preview.Input.Git.HeadSHA)
		if preview.Input.Git.MergeBase != "" {
			fmt.Fprintf(&b, "- Merge base `%s`\n", preview.Input.Git.MergeBase)
		}
	}
	if len(preview.Limitations) > 0 {
		b.WriteString("\n## Limitations\n\n")
		for _, limitation := range preview.Limitations {
			fmt.Fprintf(&b, "- %s\n", markdownCell(limitation))
		}
	}
	b.WriteString("\n_No model call or publication was performed._\n")
	_, err := io.WriteString(w, b.String())
	if err != nil {
		return review.WrapError(review.ClassInternal, "cli.preview", err)
	}
	return nil
}

func exitForOutcome(outcome engine.RunOutcome, err error) int {
	if err != nil {
		return exitForError(err)
	}
	if outcome.Preview != nil {
		return ExitSuccess
	}
	switch outcome.Result.Status {
	case review.StatusSkipped:
		return ExitSuccess
	case review.StatusCompleted:
		if outcome.Result.Verdict == review.VerdictChangesRequested {
			return ExitBlocking
		}
		return ExitSuccess
	default:
		return ExitExecution
	}
}
