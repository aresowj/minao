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
	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/engine"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/integration/github/intake"
	githubtarget "github.com/aresowj/minao/internal/integration/github/target"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/reconcile"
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
	findings  *findingsContext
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
	if opts.Watch {
		return runWatchReview(ctx, app, opts)
	}
	return runReviewOnce(ctx, app, opts)
}

func runReviewOnce(ctx context.Context, app *App, opts ReviewOptions) int {
	if err := validateExplicitFixBackend(opts); err != nil {
		app.fail(err)
		return exitForError(err)
	}
	bs, err := app.backendSettings()
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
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
		skip := *prepared.skip
		if prepared.findings != nil && len(skip.Findings) == 0 {
			skip.Findings = reconcile.ActiveFindings(prepared.findings.prior)
		}
		exitCode := ExitSuccess
		if prepared.findings != nil && prepared.findings.hasBlockers() {
			exitCode = ExitBlocking
		}
		if err := renderReviewResult(app.Stdout(), skip, opts.Format); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return exitCode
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
	promptOptions.BackendGuidance = app.effectivePromptGuidance(prepared.findings, promptOptions.BackendGuidance)
	profileName := ""
	if profile != nil {
		profileName = strings.TrimSpace(cfg.Settings.Profile)
	}
	var publisher review.Publisher = prepared.publisher
	if prepared.findings != nil && publisher != nil {
		publisher = &reconcilingPublisher{
			inner:           publisher,
			session:         prepared.findings,
			embedCheckpoint: prepared.findings.scope.Kind == reconcile.ScopeKindPR,
		}
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   app.Discovery(),
		Source:      prepared.source,
		BackendFor:  app.backendFactory(cfg, reg, selection, prepared.fix.state, bs),
		Publisher:   publisher,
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
	if prepared.findings != nil && !opts.DryRun && outcome.Result.Status == review.StatusCompleted {
		reconciled, applyErr := prepared.findings.apply(outcome.Result)
		if applyErr != nil {
			app.fail(applyErr)
			return ExitExecution
		}
		outcome.Result = reconciled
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
	target := ""
	if changes, changesErr := source.Changes(ctx); changesErr == nil {
		target = localTargetDigest(changes)
	}
	var wrapped review.InputSource = source
	wrapped = wrapAttachments(wrapped, opts.Attachments)
	request, err := a.buildRequest(opts, "", "", subject, map[string]string{
		"input_mode": string(mode),
	})
	if err != nil {
		return nil, err
	}
	wrapped, findings, err := a.prepareFindingsForLocal(ctx, opts, wrapped, target)
	if err != nil {
		return nil, err
	}
	prepared := &preparedReview{source: wrapped, request: request, findings: findings, closeFn: func() {}}
	if opts.Incremental && len(opts.Attachments) == 0 && findings != nil && findings.priorExists && findings.prior.Target != "" &&
		findings.prior.Target == target {
		prepared.skip = ptrReviewResult(findings.skipResult("no local changes since the last incremental review; previous finding state was preserved"))
	}
	return prepared, nil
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
	findings, err := func() (*findingsContext, error) {
		scope, _, scopeErr := a.localFindingsScope(ctx, opts)
		if scopeErr != nil {
			return nil, scopeErr
		}
		return a.newFindingsContext(scope, headOID, opts.Incremental)
	}()
	if err != nil {
		return nil, err
	}
	effectiveBase := baseOID
	narrowed := false
	if opts.Incremental && findings != nil && findings.priorExists && findings.prior.Target != "" {
		priorTarget := findings.prior.Target
		switch {
		case priorTarget == headOID:
			effectiveBase = headOID
			narrowed = true
		case priorTarget != baseOID:
			if ancestor, ancestorErr := gitinput.IsAncestor(ctx, repoDir, priorTarget, headOID); ancestorErr == nil && ancestor {
				effectiveBase = priorTarget
				narrowed = true
			}
		}
	}
	if narrowed && findings != nil {
		findings.scopeIncremental = true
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
		Base:    effectiveBase,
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
	if findings != nil {
		wrapped = findings.wrapSource(wrapped)
	}
	prepared := &preparedReview{
		source:   wrapped,
		request:  request,
		findings: findings,
		closeFn:  func() { _ = snapshot.Close() },
	}
	if narrowed && len(opts.Attachments) == 0 {
		if changes, changesErr := source.Changes(ctx); changesErr == nil && changes.Empty() {
			prepared.skip = ptrReviewResult(findings.skipResult("no new commits since the last incremental local review"))
		}
	}
	ok = true
	return prepared, nil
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
		Now:           a.now,
	})
	repository, err := preparer.ResolveRepository(ctx, opts.Repo)
	if err != nil {
		return nil, err
	}
	prepareOptions := app.PrepareOptions{
		RequestID: preparer.NewRequestID(),
		Publish:   opts.Publish,
		Fix:       opts.Fix,
		Reviewers: append([]string(nil), opts.Reviewers...),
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
	var findings *findingsContext
	source := prepared.Source
	if prepared.Skip == nil {
		target := ""
		if prepared.Snapshot != nil {
			if head, headErr := gitinput.ResolveCommit(ctx, prepared.Snapshot.Dir(), "HEAD"); headErr == nil {
				target = head
			}
		}
		scope := reconcile.Scope{Repository: repository, Kind: reconcile.ScopeKindPR, Name: strconv.Itoa(opts.PR)}
		if opts.TransferLocal {
			if _, transferErr := a.transferLocalFindingsToPR(ctx, scope, false); transferErr != nil {
				_ = prepared.Close()
				return nil, transferErr
			}
		}
		findings, err = a.newFindingsContext(scope, target, opts.Incremental)
		if err != nil {
			_ = prepared.Close()
			return nil, err
		}
		source = findings.wrapSource(source)
	}
	return &preparedReview{
		source:    source,
		request:   prepared.Request,
		publisher: prepared.Publisher,
		fix:       fix,
		findings:  findings,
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

func ptrReviewResult(result review.ReviewResult) *review.ReviewResult {
	return &result
}
