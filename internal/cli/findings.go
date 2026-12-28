package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/engine"
	gitinput "github.com/aresowj/minao/internal/input/git"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
	rt "github.com/aresowj/minao/internal/runtime"
)

func (a *App) findingsNow() time.Time {
	if a.opts.Now != nil {
		return a.opts.Now()
	}
	return time.Now()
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

func localTargetDigest(changes gitinput.ChangeSet) string {
	return reconcile.TargetDigest(strings.Join(changes.Files, "\n"), changes.Stat, changes.Diff)
}

func localFindingsScopeName(opts ReviewOptions) string {
	switch {
	case opts.BaseSet:
		return "base:" + strings.TrimSpace(opts.Base)
	case opts.Staged:
		return "staged"
	default:
		return "changes"
	}
}

func validLocalFindingsScope(name string) bool {
	name = strings.TrimSpace(name)
	if name == "changes" || name == "staged" {
		return true
	}
	return strings.HasPrefix(name, "base:") && strings.TrimSpace(strings.TrimPrefix(name, "base:")) != ""
}

type localFindingsSession struct {
	scope          reconcile.Scope
	store          *reconcile.Store
	state          reconcile.State
	exists         bool
	target         string
	hasAttachments bool
	storageOK      bool
	loadErr        string
	now            func() time.Time
}

func (a *App) newLocalFindingsSession(ctx context.Context, opts ReviewOptions, target string) (*localFindingsSession, error) {
	repository, err := a.localRepositoryKey(ctx)
	if err != nil {
		return nil, err
	}
	scope := reconcile.Scope{Repository: repository, Name: localFindingsScopeName(opts)}
	if err := scope.Validate(); err != nil {
		return nil, err
	}
	session := &localFindingsSession{
		scope:          scope,
		state:          reconcile.NewState(scope),
		target:         target,
		hasAttachments: len(opts.Attachments) > 0,
		now:            a.findingsNow,
	}
	root, err := reconcile.RootFromEnv(a.environ(), a.home())
	if err != nil {
		session.loadErr = "Finding state directory is unavailable: " + err.Error()
		return session, nil
	}
	store, err := reconcile.NewStore(root, scope)
	if err != nil {
		session.loadErr = "Finding state is unavailable: " + err.Error()
		return session, nil
	}
	session.store = store
	state, exists, err := store.Load()
	if err != nil {
		session.loadErr = "Finding state could not be read and will not be overwritten: " + err.Error()
		return session, nil
	}
	session.state = state
	session.exists = exists
	session.storageOK = true
	return session, nil
}

func (s *localFindingsSession) shouldSkip(attachments int) bool {
	return s != nil && attachments == 0 && !s.hasAttachments && s.exists &&
		!s.state.HasAttachments && s.state.Target != "" && s.state.Target == s.target
}

func (s *localFindingsSession) skipResult(profile *provider.ResolvedProfile) (review.ReviewResult, bool) {
	summary := "No local changes since the last incremental review; active findings were preserved."
	limitations := []string{"Model review skipped because the local diff target is unchanged since the last incremental review."}
	return engine.SkippedResult(profile, reconcile.Findings(s.state.Findings), summary, limitations)
}

func (s *localFindingsSession) wrapSource(base review.InputSource) review.InputSource {
	if s == nil || base == nil || len(s.state.Findings) == 0 {
		return base
	}
	prior := reconcile.Findings(s.state.Findings)
	text := output.CanonicalReviewMarkdown(
		review.VerdictComment,
		"Previous active findings from an earlier local incremental review.",
		prior,
		nil,
		nil,
	)
	return previousReviewSource{base: base, text: text}
}

func (s *localFindingsSession) adjustParsed(parsed *review.ExecutionResult) error {
	if s == nil || parsed == nil {
		return nil
	}
	if len(parsed.Findings) > 0 {
		records := reconcile.Deduplicate(s.state.Findings, parsed.Findings, s.now())
		parsed.Findings = reconcile.Findings(records)
	}
	if len(s.state.Findings) > 0 {
		parsed.PreviousFindings = reconcile.MergePrevious(s.state.Findings, parsed.PreviousFindings)
	}
	if s.loadErr != "" {
		parsed.Limitations = appendUniqueLimitation(parsed.Limitations, s.loadErr)
	}
	return nil
}

func (s *localFindingsSession) record(profile *provider.ResolvedProfile, result review.ReviewResult) (review.ReviewResult, error) {
	if s == nil || !s.storageOK || s.store == nil {
		return result, nil
	}
	finalized := result
	updatedState, err := s.store.Update(func(current reconcile.State) (reconcile.State, error) {
		mergedPrevious := reconcile.MergePrevious(current.Findings, result.PreviousFindings)
		if len(mergedPrevious) != len(result.PreviousFindings) {
			candidate := result
			candidate.PreviousFindings = mergedPrevious
			refinalized, refineErr := engine.RefinalizeResult(profile, candidate)
			if refineErr != nil {
				return reconcile.State{}, refineErr
			}
			finalized = refinalized
		}
		return reconcile.UpdateState(s.scope, current, s.target, s.hasAttachments, finalized.Findings, finalized.PreviousFindings, s.now()), nil
	})
	if err != nil {
		message := "Finding state could not be saved: " + err.Error()
		finalized.Limitations = appendUniqueLimitation(finalized.Limitations, message)
		refinalized, refineErr := engine.RefinalizeResult(profile, finalized)
		if refineErr != nil {
			return finalized, refineErr
		}
		return refinalized, nil
	}
	s.state = updatedState
	s.exists = true
	return finalized, nil
}

func appendUniqueLimitation(values []string, value string) []string {
	value = strings.TrimSpace(rt.NewRedactor().Redact(value))
	value = truncateUTF8Value(value, 512)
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

func truncateUTF8Value(value string, maxBytes int) string {
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

type previousReviewSource struct {
	base review.InputSource
	text string
}

func (s previousReviewSource) Collect(ctx context.Context, request review.ReviewRequest) (review.ReviewContext, error) {
	collected, err := s.base.Collect(ctx, request)
	if err != nil {
		return review.ReviewContext{}, err
	}
	collected.Text = append(collected.Text, review.LabeledText{Label: "local:previous-review", Text: s.text})
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return collected, nil
}

// --- findings command surface ---

type findingsOptions struct {
	Format output.Format
	Scope  string
	Help   bool
}

func findingsUsage() string {
	return `Usage:
  minao findings list [--scope <changes|staged|base:<rev>>] [--format json|markdown]

List active findings from private bounded local incremental state. State is
isolated by repository and local scope. Use --format json for machine-readable
output or --json as a shorthand.
`
}

func parseFindingsArgs(args []string) (findingsOptions, error) {
	opts := findingsOptions{Format: output.FormatMarkdown}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		opts.Help = true
		return opts, nil
	}
	if args[0] != "list" {
		return findingsOptions{}, fmt.Errorf("unknown findings subcommand %q", args[0])
	}
	args = args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" || arg == "--help" || arg == "help" {
			opts.Help = true
			continue
		}
		if !strings.HasPrefix(arg, "--") {
			return findingsOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			opts.Help = true
		case "json":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return findingsOptions{}, err
			}
			if v {
				opts.Format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return findingsOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		case "scope":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return findingsOptions{}, err
			}
			opts.Scope = value
		default:
			return findingsOptions{}, fmt.Errorf("unknown findings flag --%s", name)
		}
	}
	if opts.Scope != "" {
		name := strings.TrimPrefix(strings.TrimSpace(opts.Scope), "local:")
		if !validLocalFindingsScope(name) {
			return findingsOptions{}, fmt.Errorf("invalid --scope %q", opts.Scope)
		}
		opts.Scope = name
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
	return runFindingsList(ctx, app, opts)
}

func runFindingsList(ctx context.Context, app *App, opts findingsOptions) int {
	root, err := reconcile.RootFromEnv(app.environ(), app.home())
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	repository, err := app.localRepositoryKey(ctx)
	if err != nil {
		app.fail(err)
		return ExitExecution
	}
	var reports []reconcile.Report
	if opts.Scope != "" {
		scope := reconcile.Scope{Repository: repository, Name: opts.Scope}
		store, err := reconcile.NewStore(root, scope)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		state, exists, err := store.Load()
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		if exists {
			reports = append(reports, reconcile.ReportForState(scope, state))
		}
	} else {
		states, err := reconcile.ListRepository(root, repository)
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		for _, state := range states {
			scope := reconcile.Scope{Repository: repository, Name: state.Name}
			reports = append(reports, reconcile.ReportForState(scope, state))
		}
	}
	if err := app.writeFindingsReports(app.Stdout(), reports, opts.Format); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func (a *App) writeFindingsReports(w io.Writer, reports []reconcile.Report, format output.Format) error {
	if format == output.FormatJSON {
		out := struct {
			Version string             `json:"version"`
			Scopes  []reconcile.Report `json:"scopes"`
		}{Version: reconcile.StateVersion, Scopes: reports}
		if out.Scopes == nil {
			out.Scopes = []reconcile.Report{}
		}
		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return encoder.Encode(out)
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
		code := runReviewOnce(ctx, app, opts)
		lastCode = code
		runs++
		if opts.WatchMaxRuns > 0 && runs >= opts.WatchMaxRuns {
			return code
		}
		if code == ExitInvalid || code == ExitUnavailable {
			return code
		}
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
review when the selected local Git diff changes. Use --watch-interval <duration>
(default 2s) and --watch-max-runs <n> to bound runs. Stop with Ctrl-C.
`
}

func runWatchCommand(ctx context.Context, app *App, args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(app.Stdout(), watchUsage())
		return ExitSuccess
	}
	mode := false
	for _, arg := range args {
		if arg == "--changes" || arg == "--staged" || arg == "--base" || strings.HasPrefix(arg, "--base=") {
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

Run an incremental staged review for a Git pre-commit hook. Unchanged staged
diffs skip the model but preserve active findings and still return blocking
status when a finding meets the configured blocking severity (default high).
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
