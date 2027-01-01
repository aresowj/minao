package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/autofix"
	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/engine"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/input/repoctx"
	"github.com/aresowj/minao/internal/integration/github/intake"
	githubtarget "github.com/aresowj/minao/internal/integration/github/target"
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
	publisher review.Publisher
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
	// The environment opt-in only applies to Git/GitHub scopes that support
	// repository context; a global export must not break material reviews.
	if !opts.RepoContextSet && (opts.Changes || opts.Staged || opts.BaseSet || opts.PRSet) {
		if enabled, set, err := app.envBoolOptional("MINAO_REPO_CONTEXT"); err != nil {
			app.fail(err)
			return ExitInvalid
		} else if set {
			opts.RepoContext = enabled
			opts.RepoContextSet = true
		}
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
	bs.allowProfileAuth = opts.UseProfileAuth
	permissions, err := opts.reviewPermissions()
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	cfg, err := app.loadConfig(provider.Settings{
		Provider:    opts.Provider,
		Profile:     opts.Profile,
		Model:       opts.Model,
		Effort:      opts.Effort,
		Permissions: permissions,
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
		PathRules:           cfg.PathRules,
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
		Check:            provider.CheckOptions{FreshOpenCode: bs.freshOpenCode, DisableProfileAuth: !bs.allowProfileAuth},
		ExplicitProvider: opts.Provider,
		ExplicitModel:    opts.Model,
		RepoProvider:     repoProvider,
		RepoModel:        repoModel,
		Profile:          profile,
		ProfileName:      profileName,
		DryRun:           opts.DryRun,
		PreviewFiles:     opts.PreviewFiles,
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
		original := autofix.OriginalReviewFromResult(outcome.Result)
		err := autofix.Deliver(ctx, autofix.Options{
			Exclusions:     reviewExclusions(cfg, opts),
			Snapshot:       prepared.fix.snapshot,
			Grant:          prepared.fix.state.grant,
			OriginalReview: original,
			ReReview: func(reviewCtx context.Context, patch workspace.FixPatch, original *autofix.OriginalReview) (review.ReviewResult, error) {
				return app.reReviewFixPatch(reviewCtx, cfg, reg, opts, bs, profile, profileName, promptOptions, prepared.request, prepared.fix.snapshot.Dir(), patch, original, observer)
			},
		})
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
	}
	return exit
}

func (a *App) reReviewFixPatch(ctx context.Context, cfg provider.Config, reg *provider.Registry, opts ReviewOptions, bs backendSettings, profile *provider.ResolvedProfile, profileName string, promptOptions engine.PromptOptions, baseRequest review.ReviewRequest, workspaceDir string, patch workspace.FixPatch, original *autofix.OriginalReview, observer review.Observer) (review.ReviewResult, error) {
	selection := backendSelection{
		Provider:         cfg.Settings.Provider,
		Model:            cfg.Settings.Model,
		RequestedBackend: opts.Backend,
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   a.Discovery(),
		Source:      autofix.StaticSource{Context: autofix.PatchContext(workspaceDir, patch, original)},
		BackendFor:  a.backendFactory(cfg, reg, selection, fixState{}, bs),
		Diagnostics: a.Stderr(),
		Observer:    observer,
		Profile:     profile,
		ProfileName: profileName,
		Prompt:      promptOptions,
	})
	if err != nil {
		return review.ReviewResult{}, err
	}
	repoProvider, repoModel := cfg.RepoOverride()
	outcome, runErr := eng.Run(ctx, autofix.ReReviewRequest(baseRequest, patch), engine.RunOptions{
		Check:            provider.CheckOptions{FreshOpenCode: bs.freshOpenCode, DisableProfileAuth: !bs.allowProfileAuth},
		ExplicitProvider: opts.Provider,
		ExplicitModel:    opts.Model,
		RepoProvider:     repoProvider,
		RepoModel:        repoModel,
		Profile:          profile,
		ProfileName:      profileName,
	}, observer)
	return outcome.Result, runErr
}

func (a *App) prepareReview(ctx context.Context, cfg provider.Config, reg *provider.Registry, opts ReviewOptions, bs backendSettings) (*preparedReview, error) {
	switch {
	case opts.PRSet:
		return a.preparePullRequest(ctx, cfg, reg, opts, bs)
	case opts.BaseSet:
		return a.prepareBaseReview(ctx, cfg, opts)
	case opts.Changes:
		return a.prepareLocalSource(ctx, cfg, opts, gitinput.LocalChanges, "local working tree changes")
	case opts.Staged:
		return a.prepareLocalSource(ctx, cfg, opts, gitinput.LocalStaged, "staged Git changes")
	default:
		return a.prepareMaterialReview(ctx, cfg, opts)
	}
}

func (a *App) prepareMaterialReview(ctx context.Context, cfg provider.Config, opts ReviewOptions) (*preparedReview, error) {
	source := material.New(material.Options{
		Inputs:      append([]string(nil), opts.Inputs...),
		Attachments: append([]string(nil), opts.Attachments...),
		Stdin:       a.Stdin(),
		Limits:      material.DefaultLimits(),
		Exclusions:  reviewExclusions(cfg, opts),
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

func (a *App) prepareLocalSource(ctx context.Context, cfg provider.Config, opts ReviewOptions, mode gitinput.LocalMode, subject string) (*preparedReview, error) {
	includeUntracked := cfg.IncludeUntrackedEnabled()
	if opts.IncludeUntracked != nil {
		includeUntracked = *opts.IncludeUntracked
	}
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: a.WorkDir(),
		Mode:    mode,
		DiffOptions: gitinput.DiffOptions{
			TrustedExclusions: reviewExclusions(cfg, opts),
			IncludeUntracked:  &includeUntracked,
		},
	})
	if err != nil {
		return nil, err
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		return nil, err
	}
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": string(mode),
	})
	if err != nil {
		return nil, err
	}
	if changes.Empty() && len(changes.Limitations) == 0 && len(opts.Attachments) == 0 {
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: "no reviewable files changed"}
		return &preparedReview{source: source, request: request, skip: &skip, closeFn: func() {}}, nil
	}
	var input review.InputSource = source
	if opts.RepoContext && !changes.Empty() {
		input = repoctx.Wrap(input, reviewExclusions(cfg, opts),
			changes.Files,
			func(ctx context.Context) (repoctx.FileTree, error) {
				if mode == gitinput.LocalStaged {
					return gitinput.NewIndexTree(ctx, a.WorkDir())
				}
				return gitinput.NewWorktreeTree(ctx, a.WorkDir(), includeUntracked)
			})
	}
	input = wrapAttachments(input, opts.Attachments, reviewExclusions(cfg, opts)...)
	return &preparedReview{source: input, request: request, closeFn: func() {}}, nil
}

func (a *App) prepareBaseReview(ctx context.Context, cfg provider.Config, opts ReviewOptions) (*preparedReview, error) {
	repoDir := a.WorkDir()
	headOID, err := gitinput.ResolveCommit(ctx, repoDir, "HEAD")
	if err != nil {
		return nil, err
	}
	baseOID, err := gitinput.ResolveCommit(ctx, repoDir, opts.Base)
	if err != nil {
		return nil, err
	}
	source, err := gitinput.NewLocalSource(gitinput.LocalOptions{
		RepoDir: repoDir,
		Mode:    gitinput.LocalBranch,
		Base:    baseOID,
		Head:    headOID,
		DiffOptions: gitinput.DiffOptions{
			TrustedExclusions: reviewExclusions(cfg, opts),
		},
	})
	if err != nil {
		return nil, err
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		return nil, err
	}
	subject := fmt.Sprintf("local Git changes from %s", opts.Base)
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": "base",
		"base":       opts.Base,
	})
	if err != nil {
		return nil, err
	}
	if changes.Empty() && len(changes.Limitations) == 0 && len(opts.Attachments) == 0 {
		skip := review.ReviewResult{Status: review.StatusSkipped, Summary: "no reviewable files changed"}
		return &preparedReview{source: source, request: request, skip: &skip, closeFn: func() {}}, nil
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
	var input review.InputSource = source
	if opts.RepoContext && !changes.Empty() {
		input = repoctx.Wrap(input, reviewExclusions(cfg, opts),
			changes.Files,
			func(ctx context.Context) (repoctx.FileTree, error) {
				return gitinput.NewCommitTree(ctx, repoDir, headOID)
			})
	}
	var wrapped review.InputSource = workspaceSource{base: input, workspace: snapshot.Dir()}
	wrapped = wrapAttachments(wrapped, opts.Attachments, reviewExclusions(cfg, opts)...)
	ok = true
	return &preparedReview{
		source:  wrapped,
		request: request,
		closeFn: func() { _ = snapshot.Close() },
	}, nil
}

// preparePullRequest is the compatibility shim from --pr flags to the GitHub
// change-target adapter. Local material and Git preparation remain CLI-local
// until their own target adapter lands.
func (a *App) preparePullRequest(ctx context.Context, cfg provider.Config, reg *provider.Registry, opts ReviewOptions, bs backendSettings) (*preparedReview, error) {
	client, err := a.githubClient()
	if err != nil {
		return nil, err
	}
	preparer := githubtarget.NewPreparer(githubtarget.Options{
		Client:        client,
		Config:        &cfg,
		Registry:      reg,
		Discovery:     a.Discovery(),
		FreshOpenCode: bs.freshOpenCode,
		RepoDir:       a.WorkDir(),
		TempParent:    a.opts.TempParent,
		Environ:       a.environ(),
		Exclusions:    append([]string(nil), opts.Exclusions...),
		Now:           a.now,
	})
	repository, err := preparer.ResolveRepository(ctx, opts.Repo)
	if err != nil {
		return nil, err
	}
	prepareOptions := app.PrepareOptions{
		RequestID:         preparer.NewRequestID(),
		Publish:           opts.Publish,
		Fix:               opts.Fix,
		Reviewers:         append([]string(nil), opts.Reviewers...),
		RepositoryContext: opts.RepoContext,
	}
	if opts.Publish {
		approvalPolicy := opts.ApprovalPolicy
		if approvalPolicy == "" {
			approvalPolicy = cfg.Publication.Approval
		}
		prepareOptions.ApprovalPolicy = approvalPolicy
	}
	if opts.InstructionsSet {
		prepareOptions.Instructions = strings.TrimSpace(opts.Instructions)
	}
	prepared, err := preparer.Prepare(ctx, app.TargetSpec{
		Kind: app.TargetKindChange,
		Change: &app.ChangeTarget{
			IntegrationID: githubtarget.IntegrationID,
			Host:          githubtarget.DefaultHost,
			Project:       repository,
			ChangeID:      strconv.Itoa(opts.PR),
		},
	}, prepareOptions)
	if err != nil {
		return nil, err
	}
	fix := runFix{snapshot: prepared.Snapshot}
	if prepared.FixEnabled() {
		fix.state = fixState{enabled: true, grant: prepared.FixGrant}
	}
	return &preparedReview{
		source:    prepared.Source,
		request:   prepared.Request,
		publisher: prepared.Publisher,
		fix:       fix,
		skip:      prepared.Skip,
		closeFn:   func() { _ = prepared.Close() },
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

func reviewExclusions(cfg provider.Config, opts ReviewOptions) []string {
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
	add(cfg.InputExclusions())
	add(opts.Exclusions)
	return out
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

func wrapAttachments(base review.InputSource, attachments []string, exclusions ...string) review.InputSource {
	if len(attachments) == 0 {
		return base
	}
	return attachmentSource{
		base: base,
		collector: material.New(material.Options{
			Attachments: append([]string(nil), attachments...),
			Limits:      material.DefaultLimits(),
			Exclusions:  append([]string(nil), exclusions...),
		}),
	}
}

func (s attachmentSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	extra, err := s.collector.CollectAllowEmpty(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Attachments = append(collected.Attachments, extra.Attachments...)
	collected.Units = append(collected.Units, extra.Units...)
	collected.Limitations = append(collected.Limitations, extra.Limitations...)
	if extra.Coverage != nil {
		if collected.Coverage == nil {
			copy := *extra.Coverage
			collected.Coverage = &copy
		} else {
			collected.Coverage.Selected += extra.Coverage.Selected
			collected.Coverage.Reviewed += extra.Coverage.Reviewed
			collected.Coverage.Excluded += extra.Coverage.Excluded
			collected.Coverage.Failed += extra.Coverage.Failed
			collected.Coverage.Truncated += extra.Coverage.Truncated
		}
	}
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, review.WrapError(review.ClassInvalidRequest, "cli.attach", err)
	}
	return collected, nil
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
	if len(preview.PathRules) > 0 {
		b.WriteString("\n## Applicable Path Rules\n\n")
		for _, rule := range preview.PathRules {
			fmt.Fprintf(&b, "- `%s`\n", markdownCell(rule.ID))
		}
	}
	b.WriteString("\n## Input\n\n")
	for _, block := range preview.Input.Text {
		fmt.Fprintf(&b, "- `%s` (%d bytes)\n", markdownCell(block.Label), block.Bytes)
		if block.Preview != "" {
			b.WriteString("\n  Redacted preview:\n\n")
			for _, line := range strings.Split(block.Preview, "\n") {
				fmt.Fprintf(&b, "      %s\n", line)
			}
			b.WriteString("\n")
		}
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
