package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/engine"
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
		fmt.Fprint(app.Stdout(), reviewTargetUsage())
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
	target, err := a.targetSpecForReview(ctx, cfg, reg, opts, bs)
	if err != nil {
		return nil, err
	}
	catalog, err := a.targetCatalog(cfg, reg, bs)
	if err != nil {
		return nil, err
	}
	prepareOptions := app.PrepareOptions{
		RequestID: a.newRequestID(),
		Publish:   opts.Publish,
		Fix:       opts.Fix,
		Reviewers: append([]string(nil), opts.Reviewers...),
	}
	if opts.InstructionsSet {
		prepareOptions.Instructions = strings.TrimSpace(opts.Instructions)
	}
	prepared, err := catalog.Prepare(ctx, target, prepareOptions)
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

func (a *App) now() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now()
	}
	return time.Now()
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
