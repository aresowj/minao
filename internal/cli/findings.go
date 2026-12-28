package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

type findingsContext struct {
	mu sync.Mutex

	scope               reconcile.Scope
	store               *reconcile.Store
	prior               reconcile.State
	priorExists         bool
	target              string
	incremental         bool
	scopeIncremental    bool
	fixAttempted        bool
	guidanceActive      bool
	includePriorContext bool
	embedCheckpoint     bool
	storageOK           bool
	loadErr             string
	now                 func() time.Time

	reconciled  bool
	lastResult  review.ReviewResult
	lastOutcome *reconcile.Outcome
}

func (a *App) findingsNow() func() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now
	}
	return time.Now
}

func (a *App) localRepositoryKey(ctx context.Context) (string, error) {
	root, err := gitinput.RepositoryRoot(ctx, a.WorkDir())
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(root); evalErr == nil {
		root = resolved
	}
	return filepath.Clean(root), nil
}

func (a *App) newFindingsContext(scope reconcile.Scope, target string, incremental bool) (*findingsContext, error) {
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	ctx := &findingsContext{
		scope:           scope,
		target:          target,
		incremental:     incremental,
		guidanceActive:  incremental,
		embedCheckpoint: scope.Kind == reconcile.ScopeKindPR,
		now:             a.findingsNow(),
	}
	root, err := reconcile.RootFromEnv(a.environ(), a.home())
	if err != nil {
		ctx.loadErr = "Finding state directory is unavailable: " + err.Error()
		ctx.prior = reconcile.NewState(scope)
		return ctx, nil
	}
	store, err := reconcile.NewStore(root, scope)
	if err != nil {
		return nil, err
	}
	ctx.store = store
	state, exists, err := store.Load()
	if err != nil {
		ctx.loadErr = "Finding state could not be read and will not be overwritten: " + err.Error()
		ctx.prior = reconcile.NewState(scope)
		return ctx, nil
	}
	ctx.prior = state
	ctx.priorExists = exists
	ctx.storageOK = true
	ctx.guidanceActive = incremental || len(state.Records) > 0
	ctx.includePriorContext = len(state.Records) > 0 && (incremental || scope.Kind == reconcile.ScopeKindPR)
	ctx.embedCheckpoint = scope.Kind == reconcile.ScopeKindPR
	return ctx, nil
}

func (f *findingsContext) wrapSource(base review.InputSource) review.InputSource {
	if f == nil || base == nil || !f.includePriorContext || len(f.prior.Records) == 0 {
		return base
	}
	return reconcile.Source{Base: base, Prior: f.prior}
}

func (f *findingsContext) apply(result review.ReviewResult) (review.ReviewResult, error) {
	if f == nil {
		return result, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reconciled {
		return f.lastResult, nil
	}
	if result.Status != review.StatusCompleted {
		f.lastResult = result
		f.reconciled = true
		return result, nil
	}
	obs := reconcile.Observation{
		Result:       result,
		Target:       f.target,
		Incremental:  f.scopeIncremental,
		FixAttempted: f.fixAttempted,
	}
	outcome, err := (reconcile.Reconciler{Now: f.now}).Reconcile(f.prior, f.scope, obs)
	if err != nil {
		return result, err
	}
	if f.loadErr != "" {
		outcome.Result.Limitations = appendUniqueLimited(outcome.Result.Limitations, f.loadErr, 512)
		outcome.Report.Limitations = appendUniqueLimited(outcome.Report.Limitations, f.loadErr, 512)
	}
	hadStructured := result.StructuredFindings || len(result.Findings) > 0 || len(result.FindingUpdates) > 0
	if f.storageOK && f.store != nil && (len(outcome.State.Records) > 0 || f.priorExists || hadStructured) {
		if saveErr := f.store.Save(outcome.State); saveErr != nil {
			message := "Finding state could not be saved: " + saveErr.Error()
			outcome.Result.Limitations = appendUniqueLimited(outcome.Result.Limitations, message, 512)
			outcome.Report.Limitations = appendUniqueLimited(outcome.Report.Limitations, message, 512)
		}
	}
	if reconcile.RenderingNeed(outcome.Report) && strings.TrimSpace(outcome.Result.Markdown) != "" {
		appendix := reconcile.ReconciliationAppendix(outcome.Report)
		if appendix != "" {
			outcome.Result.Markdown = strings.TrimRight(outcome.Result.Markdown, "\n") + "\n\n" + appendix + "\n"
		}
	}
	f.lastOutcome = &outcome
	f.lastResult = outcome.Result
	f.reconciled = true
	return f.lastResult, nil
}

func (f *findingsContext) publicationCopy(result review.ReviewResult) review.ReviewResult {
	if f == nil || !f.embedCheckpoint {
		return result
	}
	if f.lastOutcome == nil || len(f.lastOutcome.State.Records) == 0 {
		return reconcile.SanitizePublication(result)
	}
	embedded, err := reconcile.EmbedCheckpoint(f.scope, f.lastOutcome.State, result)
	if err != nil {
		return reconcile.SanitizePublication(result)
	}
	return embedded
}

func (f *findingsContext) skipResult(summary string) review.ReviewResult {
	skip := review.ReviewResult{Status: review.StatusSkipped, Summary: summary}
	if f == nil {
		return skip
	}
	active := reconcile.ActiveFindings(f.prior)
	if len(active) == 0 {
		return skip
	}
	skip.Findings = active
	blockers := 0
	for _, record := range f.prior.Records {
		if record.Blocking() {
			blockers++
		}
	}
	if blockers > 0 {
		skip.Summary = fmt.Sprintf("%s (%d active finding(s) preserved, %d blocking)", summary, len(active), blockers)
	} else {
		skip.Summary = fmt.Sprintf("%s (%d active finding(s) preserved)", summary, len(active))
	}
	return skip
}

func (f *findingsContext) hasBlockers() bool {
	if f == nil {
		return false
	}
	return reconcile.HasActiveBlocker(f.prior)
}

func appendUniqueLimited(values []string, value string, max int) []string {
	value = strings.TrimSpace(rt.NewRedactor().Redact(value))
	if max > 0 && len(value) > max {
		value = value[:max]
		for !utf8Start(value) {
			value = value[:len(value)-1]
		}
	}
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func utf8Start(value string) bool {
	if value == "" {
		return true
	}
	return value[len(value)-1]&0xC0 != 0x80
}

type reconcilingPublisher struct {
	inner           review.Publisher
	session         *findingsContext
	embedCheckpoint bool
}

var _ review.Publisher = (*reconcilingPublisher)(nil)

func (p *reconcilingPublisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	if p == nil || p.inner == nil {
		return review.WrapError(review.ClassPublish, "cli.findings", errors.New("publisher is not configured"))
	}
	if p.session != nil {
		reconciled, err := p.session.apply(result)
		if err != nil {
			return review.WrapError(review.ClassPublish, "cli.findings", err)
		}
		result = reconciled
		if p.embedCheckpoint {
			result = p.session.publicationCopy(result)
		}
	}
	return p.inner.Publish(ctx, request, result)
}

func (a *App) effectivePromptGuidance(findings *findingsContext, base string) string {
	if findings == nil || !findings.guidanceActive {
		return base
	}
	guidance := reconcile.Guidance(findings.incremental)
	if strings.TrimSpace(base) == "" {
		return guidance
	}
	return strings.TrimSpace(base) + "\n\n" + guidance
}

func (a *App) localFindingsScope(ctx context.Context, opts ReviewOptions) (reconcile.Scope, string, error) {
	repo, err := a.localRepositoryKey(ctx)
	if err != nil {
		return reconcile.Scope{}, "", err
	}
	name := string(gitinput.LocalChanges)
	if opts.Staged {
		name = string(gitinput.LocalStaged)
	}
	if opts.BaseSet {
		name = "base:" + strings.TrimSpace(opts.Base)
	}
	return reconcile.Scope{Repository: repo, Kind: reconcile.ScopeKindLocal, Name: name}, repo, nil
}

func localTargetDigest(changes gitinput.ChangeSet) string {
	return reconcile.TargetDigest(strings.Join(changes.Files, "\n"), changes.Stat, changes.Diff)
}

func (a *App) transferLocalFindingsToPR(ctx context.Context, dstScope reconcile.Scope, includeResolved bool) (reconcile.TransferReport, error) {
	var total reconcile.TransferReport
	root, err := reconcile.RootFromEnv(a.environ(), a.home())
	if err != nil {
		return total, err
	}
	repoKey, err := a.localRepositoryKey(ctx)
	if err != nil {
		return total, err
	}
	dstStore, err := reconcile.NewStore(root, dstScope)
	if err != nil {
		return total, err
	}
	dst, exists, err := dstStore.Load()
	if err != nil {
		return total, err
	}
	if !exists {
		dst = reconcile.NewState(dstScope)
	}
	sources, err := reconcile.ListRepository(root, repoKey)
	if err != nil {
		return total, err
	}
	now := a.findingsNow()()
	for _, src := range sources {
		if src.Kind != reconcile.ScopeKindLocal {
			continue
		}
		remaining := reconcile.MaxTransferRecords - total.Imported
		merged, report, err := reconcile.MergeTransferWithBudget(dst, src, dstScope, now, includeResolved, remaining)
		if err != nil {
			return total, err
		}
		dst = merged
		total.Imported += report.Imported
		total.Deduplicated += report.Deduplicated
		total.Skipped += report.Skipped
		total.IDs = append(total.IDs, report.IDs...)
	}
	if saveErr := dstStore.Save(dst); saveErr != nil {
		return total, saveErr
	}
	return total, nil
}

func (a *App) prepareFindingsForLocal(ctx context.Context, opts ReviewOptions, base review.InputSource, target string) (review.InputSource, *findingsContext, error) {
	scope, _, err := a.localFindingsScope(ctx, opts)
	if err != nil {
		return base, nil, err
	}
	findings, err := a.newFindingsContext(scope, target, opts.Incremental)
	if err != nil {
		return base, nil, err
	}
	return findings.wrapSource(base), findings, nil
}

// --- findings command surfaces ---

type findingsCommonOptions struct {
	Format          output.Format
	Scope           string
	PR              int
	PRSet           bool
	Repo            string
	Help            bool
	Sub             string
	ID              string
	Note            string
	Kind            reconcile.FeedbackKind
	KindSet         bool
	Clear           bool
	From            string
	Input           string
	Incremental     bool
	IncludeVerified bool
}

func findingsUsage() string {
	return `Usage:
  minao findings list [--scope <scope>] [--format json|markdown]
  minao findings feedback <id> --accepted-risk|--false-positive [--note <text>] [--clear]
  minao findings transfer --pr <number> [--from <scope>|all] [--include-verified]
  minao findings apply --scope <scope> --input <result.json> [--format json|markdown]

Durable finding state is private, bounded, checksummed, and isolated by
repository and scope. --pr uses --repo or GITHUB_REPOSITORY. Local scopes are
changes, staged, and base:<rev>. --format json emits machine-readable reports.

findings list flags:
  --scope <scope>        changes, staged, base:<rev>, local:<scope>, or pr:<n>.
  --pr <n>               Select a pull request scope.
  --repo <owner/name>    Repository for a PR scope (default GITHUB_REPOSITORY).
  --format json|markdown Output format (default markdown).

findings feedback flags:
  --accepted-risk        Explicitly accept the risk; suppresses blocking.
  --false-positive       Explicitly mark as a false positive; suppresses blocking.
  --clear                Remove explicit human feedback.
  --note <text>          Bounded private note (never published in checkpoints).
  --scope/--pr/--repo    Select scope; if omitted all current-repository scopes
                         with a matching finding id are updated.

findings transfer flags:
  --pr <n>               Destination PR scope (required).
  --repo <owner/name>    Repository (default GITHUB_REPOSITORY, required).
  --from <scope>|all     Local source scope(s) to copy (default all).
  --include-verified     Also transfer verified findings (default skips them).
  --format json|markdown Output format.

findings apply flags:
  --scope <scope>        Local scope to reconcile.
  --pr <n> --repo <r>    PR scope to reconcile.
  --input <path>         Review result JSON or minao-review envelope (or -).
  --format json|markdown Output format (default markdown).
`
}

func parseFindingsArgs(args []string) (findingsCommonOptions, error) {
	opts := findingsCommonOptions{Format: output.FormatMarkdown, From: "all"}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		opts.Help = true
		return opts, nil
	}
	opts.Sub = args[0]
	args = args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" || arg == "--help" || arg == "help" {
			opts.Help = true
			continue
		}
		if arg == "--" {
			for _, rest := range args[i+1:] {
				if opts.ID == "" {
					opts.ID = rest
					continue
				}
				return findingsCommonOptions{}, fmt.Errorf("unexpected argument %q", rest)
			}
			break
		}
		if !strings.HasPrefix(arg, "--") {
			if opts.Sub == "feedback" && opts.ID == "" {
				opts.ID = arg
				continue
			}
			return findingsCommonOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "json":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			if v {
				opts.Format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return findingsCommonOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		case "scope":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.Scope = value
		case "pr":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			number, err := strconv.Atoi(value)
			if err != nil || number <= 0 {
				return findingsCommonOptions{}, fmt.Errorf("--pr requires a positive integer, got %q", value)
			}
			opts.PR = number
			opts.PRSet = true
		case "repo":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			if _, err := intake.RepositoryPath(value); err != nil {
				return findingsCommonOptions{}, fmt.Errorf("invalid --repo: %w", err)
			}
			opts.Repo = value
		case "note":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			if len(value) > reconcile.MaxFeedbackNote {
				return findingsCommonOptions{}, fmt.Errorf("--note exceeds %d bytes", reconcile.MaxFeedbackNote)
			}
			opts.Note = value
		case "accepted-risk":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			if v {
				opts.Kind = reconcile.FeedbackAcceptedRisk
				opts.KindSet = true
			}
		case "false-positive":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			if v {
				opts.Kind = reconcile.FeedbackFalsePositive
				opts.KindSet = true
			}
		case "clear":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.Clear = v
		case "from":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.From = value
		case "include-verified":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.IncludeVerified = v
		case "incremental":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.Incremental = v
		case "input":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsCommonOptions{}, err
			}
			opts.Input = value
		default:
			return findingsCommonOptions{}, fmt.Errorf("unknown findings flag --%s", name)
		}
	}
	switch opts.Sub {
	case "list", "feedback", "transfer", "apply":
	default:
		return findingsCommonOptions{}, fmt.Errorf("unknown findings subcommand %q", opts.Sub)
	}
	if opts.Help {
		return opts, nil
	}
	if opts.Sub == "feedback" && opts.ID == "" {
		return findingsCommonOptions{}, errors.New("findings feedback requires a finding id")
	}
	if opts.Sub == "feedback" {
		selected := 0
		if opts.KindSet {
			selected++
		}
		if opts.Clear {
			selected++
		}
		if selected != 1 {
			return findingsCommonOptions{}, errors.New("findings feedback requires exactly one of --accepted-risk, --false-positive, or --clear")
		}
		if opts.Clear && opts.Note != "" {
			return findingsCommonOptions{}, errors.New("--note cannot be combined with --clear")
		}
	}
	if opts.Sub == "transfer" && !opts.PRSet {
		return findingsCommonOptions{}, errors.New("findings transfer requires --pr")
	}
	if opts.Sub == "apply" {
		if opts.Input == "" {
			return findingsCommonOptions{}, errors.New("findings apply requires --input")
		}
	}
	return opts, nil
}

func runFindings(ctx context.Context, app *App, args []string) int {
	opts, err := parseFindingsArgs(args)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if opts.Help {
		fmt.Fprint(app.Stdout(), findingsUsage())
		return ExitSuccess
	}
	switch opts.Sub {
	case "list":
		return runFindingsList(ctx, app, opts)
	case "feedback":
		return runFindingsFeedback(ctx, app, opts)
	case "transfer":
		return runFindingsTransfer(ctx, app, opts)
	case "apply":
		return runFindingsApply(ctx, app, opts)
	default:
		app.fail(fmt.Errorf("unknown findings subcommand %q", opts.Sub))
		return ExitInvalid
	}
}

type findingsStoreEntry struct {
	scope reconcile.Scope
	store *reconcile.Store
	state reconcile.State
}

func (a *App) findingsRootForCommand() (string, error) {
	return reconcile.RootFromEnv(a.environ(), a.home())
}

func (a *App) resolveFindingsScope(ctx context.Context, common findingsCommonOptions, allowAll bool) (repository string, scope *reconcile.Scope, err error) {
	scopeValue := strings.TrimSpace(common.Scope)
	prNumber := common.PR
	prScope := strings.HasPrefix(scopeValue, "pr:")
	if prScope {
		value := strings.TrimPrefix(scopeValue, "pr:")
		parsed, convErr := strconv.Atoi(value)
		if convErr != nil || parsed <= 0 {
			return "", nil, fmt.Errorf("invalid pr scope %q", scopeValue)
		}
		if prNumber != 0 && prNumber != parsed {
			return "", nil, fmt.Errorf("--pr %d conflicts with --scope %s", prNumber, scopeValue)
		}
		prNumber = parsed
		scopeValue = ""
	}
	if common.PRSet && prNumber == 0 {
		prNumber = common.PR
	}
	if prNumber > 0 || prScope {
		if strings.TrimSpace(common.Repo) != "" {
			repository = strings.TrimSpace(common.Repo)
		} else {
			repository = strings.TrimSpace(a.Getenv("GITHUB_REPOSITORY"))
		}
		if _, pathErr := intake.RepositoryPath(repository); pathErr != nil {
			return "", nil, errors.New("PR finding scopes require --repo <owner/name> or GITHUB_REPOSITORY")
		}
		scope = &reconcile.Scope{Repository: repository, Kind: reconcile.ScopeKindPR, Name: strconv.Itoa(prNumber)}
		return repository, scope, nil
	}
	repo, err := a.localRepositoryKey(ctx)
	if err != nil {
		return "", nil, err
	}
	if scopeValue != "" {
		name := strings.TrimPrefix(scopeValue, "local:")
		switch {
		case name == "changes" || name == "staged":
		case strings.HasPrefix(name, "base:") && strings.TrimSpace(strings.TrimPrefix(name, "base:")) != "":
		default:
			return "", nil, fmt.Errorf("invalid --scope %q", common.Scope)
		}
		scope = &reconcile.Scope{Repository: repo, Kind: reconcile.ScopeKindLocal, Name: name}
		return repo, scope, nil
	}
	if allowAll {
		return repo, nil, nil
	}
	defaultScope := reconcile.Scope{Repository: repo, Kind: reconcile.ScopeKindLocal, Name: "changes"}
	return repo, &defaultScope, nil
}

func (a *App) writeFindingsReports(w io.Writer, reports []reconcile.Report, format output.Format) error {
	if format == output.FormatJSON {
		type listOutput struct {
			Version string             `json:"version"`
			Scopes  []reconcile.Report `json:"scopes"`
			Counts  reconcile.Counts   `json:"counts"`
		}
		var out listOutput
		out.Version = reconcile.StateVersion
		out.Scopes = reports
		if out.Scopes == nil {
			out.Scopes = []reconcile.Report{}
		}
		for _, report := range reports {
			out.Counts.Total += report.Counts.Total
			out.Counts.New += report.Counts.New
			out.Counts.Confirmed += report.Counts.Confirmed
			out.Counts.Addressed += report.Counts.Addressed
			out.Counts.Verified += report.Counts.Verified
			out.Counts.Reopened += report.Counts.Reopened
			out.Counts.Active += report.Counts.Active
			out.Counts.Suppressed += report.Counts.Suppressed
			out.Counts.Blockers += report.Counts.Blockers
			out.Counts.Unresolved += report.Counts.Unresolved
		}
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(out); err != nil {
			return review.WrapError(review.ClassInternal, "cli.findings", err)
		}
		return nil
	}
	if len(reports) == 0 {
		_, err := io.WriteString(w, "# Minao Findings\n\nNo tracked findings.\n")
		return err
	}
	for i, report := range reports {
		if i > 0 {
			if _, err := io.WriteString(w, "\n"); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, reconcile.RenderReportMarkdown(report)); err != nil {
			return err
		}
	}
	return nil
}

func runFindingsList(ctx context.Context, app *App, common findingsCommonOptions) int {
	root, err := app.findingsRootForCommand()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	repository, forced, err := app.resolveFindingsScope(ctx, common, true)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	var reports []reconcile.Report
	if forced != nil {
		store, err := reconcile.NewStore(root, *forced)
		if err != nil {
			app.fail(err)
			return ExitInvalid
		}
		state, exists, err := store.Load()
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		if exists {
			reports = append(reports, reconcile.ReportForState(*forced, state))
		}
	} else {
		states, err := reconcile.ListRepository(root, repository)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		for _, state := range states {
			scope := reconcile.Scope{Repository: repository, Kind: state.Kind, Name: state.Name}
			reports = append(reports, reconcile.ReportForState(scope, state))
		}
	}
	if err := app.writeFindingsReports(app.Stdout(), reports, common.Format); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func runFindingsFeedback(ctx context.Context, app *App, common findingsCommonOptions) int {
	root, err := app.findingsRootForCommand()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	repository, forced, err := app.resolveFindingsScope(ctx, common, true)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	var entries []findingsStoreEntry
	if forced != nil {
		store, err := reconcile.NewStore(root, *forced)
		if err != nil {
			app.fail(err)
			return ExitInvalid
		}
		state, exists, err := store.Load()
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		if !exists {
			app.fail(reconcile.ErrNotFound)
			return ExitInvalid
		}
		entries = append(entries, findingsStoreEntry{scope: *forced, store: store, state: state})
	} else {
		states, err := reconcile.ListRepository(root, repository)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		for _, state := range states {
			scope := reconcile.Scope{Repository: repository, Kind: state.Kind, Name: state.Name}
			store, err := reconcile.NewStore(root, scope)
			if err != nil {
				app.fail(err)
				return ExitExecution
			}
			entries = append(entries, findingsStoreEntry{scope: scope, store: store, state: state})
		}
	}
	matched := 0
	var reports []reconcile.Report
	now := app.findingsNow()()
	for _, entry := range entries {
		has := false
		for _, record := range entry.state.Records {
			if record.ID == common.ID {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		updated, err := reconcile.SetFeedback(entry.scope, entry.state, common.ID, common.Kind, common.Note, common.Clear, now)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		if err := entry.store.Save(updated); err != nil {
			app.fail(err)
			return ExitExecution
		}
		matched++
		reports = append(reports, reconcile.ReportForState(entry.scope, updated))
	}
	if matched == 0 {
		app.fail(fmt.Errorf("%w: %s", reconcile.ErrNotFound, common.ID))
		return ExitInvalid
	}
	if err := app.writeFindingsReports(app.Stdout(), reports, common.Format); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func runFindingsTransfer(ctx context.Context, app *App, common findingsCommonOptions) int {
	_, scope, err := app.resolveFindingsScope(ctx, common, false)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if scope == nil || scope.Kind != reconcile.ScopeKindPR {
		app.fail(errors.New("findings transfer requires a PR destination (--pr and --repo or GITHUB_REPOSITORY)"))
		return ExitInvalid
	}
	root, err := app.findingsRootForCommand()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	repoKey, err := app.localRepositoryKey(ctx)
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	sources, err := reconcile.ListRepository(root, repoKey)
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	dstStore, err := reconcile.NewStore(root, *scope)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	dst, exists, err := dstStore.Load()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	if !exists {
		dst = reconcile.NewState(*scope)
	}
	from := strings.TrimSpace(common.From)
	if from == "" {
		from = "all"
	}
	var total reconcile.TransferReport
	var matchedSources []string
	now := app.findingsNow()()
	for _, src := range sources {
		if src.Kind != reconcile.ScopeKindLocal {
			continue
		}
		key := src.Kind + ":" + src.Name
		if from != "all" && from != src.Name && from != key {
			continue
		}
		matchedSources = append(matchedSources, key)
		remaining := reconcile.MaxTransferRecords - total.Imported
		merged, report, err := reconcile.MergeTransferWithBudget(dst, src, *scope, now, common.IncludeVerified, remaining)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		dst = merged
		total.Imported += report.Imported
		total.Deduplicated += report.Deduplicated
		total.Skipped += report.Skipped
		total.IDs = append(total.IDs, report.IDs...)
	}
	if from != "all" && len(matchedSources) == 0 {
		app.fail(fmt.Errorf("no local finding state matched --from %q", from))
		return ExitInvalid
	}
	if err := dstStore.Save(dst); err != nil {
		app.fail(err)
		return ExitExecution
	}
	report := reconcile.ReportForState(*scope, dst)
	if common.Format == output.FormatJSON {
		out := struct {
			Version  string                   `json:"version"`
			Sources  []string                 `json:"sources"`
			Transfer reconcile.TransferReport `json:"transfer"`
			Report   reconcile.Report         `json:"report"`
		}{
			Version:  reconcile.StateVersion,
			Sources:  matchedSources,
			Transfer: total,
			Report:   report,
		}
		if out.Sources == nil {
			out.Sources = []string{}
		}
		encoder := json.NewEncoder(app.Stdout())
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(out); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return ExitSuccess
	}
	fmt.Fprintf(app.Stdout(), "Transferred %d finding(s), deduplicated %d, skipped %d.\n\n", total.Imported, total.Deduplicated, total.Skipped)
	if _, err := io.WriteString(app.Stdout(), reconcile.RenderReportMarkdown(report)); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func runFindingsApply(ctx context.Context, app *App, common findingsCommonOptions) int {
	root, err := app.findingsRootForCommand()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	repository, scope, err := app.resolveFindingsScope(ctx, common, false)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if scope == nil {
		app.fail(errors.New("findings apply requires a concrete --scope or --pr"))
		return ExitInvalid
	}
	var data []byte
	if common.Input == "-" {
		data, err = io.ReadAll(io.LimitReader(app.Stdin(), 4<<20))
	} else {
		data, err = os.ReadFile(common.Input)
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	result, err := parseAppliedReviewResult(data)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	store, err := reconcile.NewStore(root, *scope)
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	prior, exists, err := store.Load()
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	if !exists {
		prior = reconcile.NewState(*scope)
	}
	fs := &findingsContext{
		scope:           *scope,
		store:           store,
		prior:           prior,
		priorExists:     exists,
		incremental:     common.Incremental,
		storageOK:       true,
		now:             app.findingsNow(),
		embedCheckpoint: scope.Kind == reconcile.ScopeKindPR,
	}
	reconciled, err := fs.apply(result)
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	if common.Format == output.FormatJSON && fs.lastOutcome != nil {
		out := struct {
			Version string              `json:"version"`
			Report  reconcile.Report    `json:"report"`
			Result  review.ReviewResult `json:"result"`
		}{
			Version: reconcile.StateVersion,
			Report:  fs.lastOutcome.Report,
			Result:  reconciled,
		}
		encoder := json.NewEncoder(app.Stdout())
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(out); err != nil {
			app.fail(err)
			return ExitExecution
		}
		return ExitSuccess
	}
	if fs.lastOutcome != nil {
		if _, err := io.WriteString(app.Stdout(), reconcile.RenderReportMarkdown(fs.lastOutcome.Report)); err != nil {
			app.fail(err)
			return ExitExecution
		}
	}
	_ = repository
	return ExitSuccess
}

func parseAppliedReviewResult(data []byte) (review.ReviewResult, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return review.ReviewResult{}, errors.New("input is empty")
	}
	if strings.HasPrefix(trimmed, "{") {
		// Could be a ReviewResult or a raw model envelope. Prefer ReviewResult
		// when it carries status; otherwise parse through the existing envelope parser.
		var candidate review.ReviewResult
		if err := json.Unmarshal([]byte(trimmed), &candidate); err == nil && candidate.Status != "" {
			return candidate, nil
		}
		parsed, err := output.ParseResponse(trimmed, output.ParseOptions{})
		if err != nil {
			return review.ReviewResult{}, err
		}
		return review.ReviewResult{
			Status:             parsed.Status,
			Verdict:            parsed.Verdict,
			Summary:            parsed.Summary,
			Findings:           parsed.Findings,
			Limitations:        parsed.Limitations,
			FindingUpdates:     parsed.FindingUpdates,
			Markdown:           parsed.Markdown,
			StructuredFindings: parsed.StructuredFindings,
			Attempts:           []review.Attempt{{Status: review.StatusCompleted, Verdict: parsed.Verdict}},
		}, nil
	}
	parsed, err := output.ParseResponse(trimmed, output.ParseOptions{})
	if err != nil {
		return review.ReviewResult{}, err
	}
	return review.ReviewResult{
		Status:             parsed.Status,
		Verdict:            parsed.Verdict,
		Summary:            parsed.Summary,
		Findings:           parsed.Findings,
		Limitations:        parsed.Limitations,
		FindingUpdates:     parsed.FindingUpdates,
		Markdown:           parsed.Markdown,
		StructuredFindings: parsed.StructuredFindings,
		Attempts:           []review.Attempt{{Status: review.StatusCompleted, Verdict: parsed.Verdict}},
	}, nil
}

// --- watch and hook commands ---

func (a *App) localWatchFingerprint(ctx context.Context, opts ReviewOptions) (string, error) {
	repoDir := a.WorkDir()
	var source *gitinput.LocalSource
	var err error
	switch {
	case opts.BaseSet:
		headOID, err := gitinput.ResolveCommit(ctx, repoDir, "HEAD")
		if err != nil {
			return "", err
		}
		baseOID, err := gitinput.ResolveCommit(ctx, repoDir, opts.Base)
		if err != nil {
			return "", err
		}
		source, err = gitinput.NewLocalSource(gitinput.LocalOptions{RepoDir: repoDir, Mode: gitinput.LocalBranch, Base: baseOID, Head: headOID})
		if err != nil {
			return "", err
		}
	case opts.Staged:
		source, err = gitinput.NewLocalSource(gitinput.LocalOptions{RepoDir: repoDir, Mode: gitinput.LocalStaged})
		if err != nil {
			return "", err
		}
	default:
		source, err = gitinput.NewLocalSource(gitinput.LocalOptions{RepoDir: repoDir, Mode: gitinput.LocalChanges})
		if err != nil {
			return "", err
		}
	}
	changes, err := source.Changes(ctx)
	if err != nil {
		return "", err
	}
	return localTargetDigest(changes), nil
}

func runWatchReview(ctx context.Context, app *App, opts ReviewOptions) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.WatchInterval == 0 {
		opts.WatchInterval = 2 * time.Second
	}
	opts.Watch = false
	opts.Incremental = true
	lastCode := ExitSuccess
	runs := 0
	var previous string
	for {
		if err := ctx.Err(); err != nil {
			if lastCode == ExitSuccess {
				return ExitSuccess
			}
			return lastCode
		}
		if previous == "" {
			fp, err := app.localWatchFingerprint(ctx, opts)
			if err != nil {
				app.fail(err)
				return exitForError(err)
			}
			previous = fp
		}
		current := opts
		code := runReviewOnce(ctx, app, current)
		lastCode = code
		runs++
		if opts.WatchMaxRuns > 0 && runs >= opts.WatchMaxRuns {
			return code
		}
		if code == ExitInvalid || code == ExitUnavailable {
			return code
		}
		// Wait for a content change fingerprint before the next review.
		timer := time.NewTimer(opts.WatchInterval)
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return lastCode
			case <-timer.C:
				fp, err := app.localWatchFingerprint(ctx, opts)
				if err != nil {
					app.fail(err)
					return exitForError(err)
				}
				if fp != previous {
					previous = fp
					timer.Stop()
					goto nextRun
				}
				timer.Reset(opts.WatchInterval)
			}
		}
	nextRun:
	}
}

func watchUsage() string {
	return `Usage:
  minao watch [--changes|--staged|--base <rev>] [review flags]

Foreground local watcher. Defaults to --changes --incremental and re-runs the
review when the selected local Git diff changes. Use --interval via
--watch-interval <duration> (default 2s) and --watch-max-runs <n> to bound runs.
Output is plain review output per run; use --format json for machine-readable
results. Stop with Ctrl-C (context cancellation cleanly exits).
`
}

func runWatchCommand(ctx context.Context, app *App, args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(app.Stdout(), watchUsage())
		return ExitSuccess
	}
	mode := false
	for _, arg := range args {
		if arg == "--changes" || arg == "--staged" || arg == "--base" || strings.HasPrefix(arg, "--base=") || arg == "--pr" || strings.HasPrefix(arg, "--pr=") {
			mode = true
		}
	}
	full := []string{"--watch", "--incremental"}
	if !mode {
		full = append(full, "--changes")
	}
	full = append(full, args...)
	return runReview(ctx, app, full)
}

func hookUsage() string {
	return `Usage:
  minao hook pre-commit [review flags]

Run an incremental staged review suitable for a Git pre-commit hook.
Explicit accepted-risk or false-positive feedback suppresses blocking findings;
new, confirmed, reopened, or preserved unresolved blockers return exit code 1.
Example .git/hooks/pre-commit:
  #!/bin/sh
  exec minao hook pre-commit --format markdown
`
}

func runHook(ctx context.Context, app *App, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(app.Stdout(), hookUsage())
		return ExitSuccess
	}
	if args[0] != "pre-commit" {
		app.fail(fmt.Errorf("unknown hook %q; supported hook: pre-commit", args[0]))
		return ExitInvalid
	}
	for _, arg := range args[1:] {
		if arg == "-h" || arg == "--help" || arg == "help" {
			fmt.Fprint(app.Stdout(), hookUsage())
			return ExitSuccess
		}
	}
	rest := append([]string{"--staged", "--incremental"}, args[1:]...)
	opts, err := parseReviewArgs(rest)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), hookUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if opts.Watch {
		app.fail(errors.New("hook pre-commit does not support --watch"))
		return ExitInvalid
	}
	if err := opts.Validate(); err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if opts.PRSet || opts.Fix || opts.Publish || opts.DryRun {
		app.fail(errors.New("hook pre-commit only runs local staged reviews"))
		return ExitInvalid
	}
	return runReviewOnce(ctx, app, opts)
}
