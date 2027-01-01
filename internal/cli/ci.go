package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/backend/claude"
	"github.com/aresowj/minao/internal/engine"
	ci "github.com/aresowj/minao/internal/integration/github/ci"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

// RegisterCICommands registers the GitHub Actions CI bridge command family.
// cmd/minao calls this after RegisterCommands; it is a separate function so
// callers that want only the local commands are unaffected.
func RegisterCICommands(r *Registry) error {
	if r == nil {
		return errors.New("cli: registry is nil")
	}
	return r.Register(Command{
		Name:    "ci",
		Summary: "GitHub Actions CI bridge phases (gate, debounce, prepare, execute, resume, finalize).",
		Usage:   ciUsage(),
		Run:     runCI,
	})
}

func ciUsage() string {
	return `Usage:
  minao ci gate [flags]
  minao ci debounce [flags]
  minao ci prepare [flags]
  minao ci execute [flags]
  minao ci resume [flags]
  minao ci finalize [flags]

GitHub Actions bridge phases for the reference on-demand PR review workflow.
Events are read from GITHUB_EVENT_PATH as data; phase state and one durable
status handle live in a private temporary --state-dir. Phase state never
contains credentials.

Common flags:
  --state-dir <dir>       Private per-run temporary state directory.
  --trusted-root <dir>    Isolated trusted reviewer bundle (outside workspace).
  --policy-root <dir>     Trusted configuration root (CI policy layer).
  --workspace <dir>       PR checkout (default GITHUB_WORKSPACE or cwd).
  --event-name <name>     GitHub event name (default GITHUB_EVENT_NAME).
  --event-path <path>     Event payload path (default GITHUB_EVENT_PATH).
  --repo <owner/name>     Repository (default event/GITHUB_REPOSITORY).
  --pr <number>           PR number override.
  --run-id <id>           Actions run id (default GITHUB_RUN_ID).
  --github-output[=path]  Append key=value outputs to GITHUB_OUTPUT/path.
  --json                  Emit machine-readable JSON.
  --help, -h              Show this help.

gate flags:
  --resolve-head          Fail closed resolving the PR head through the API.
prepare flags:
  --repo-context          Explicitly opt in to bounded related repository context.
debounce flags:
  --head-sha <sha>        Head commit (default event/PR_REVIEW_HEAD_SHA).
  --workflow-path <path>  Workflow path for run lookup.
  --window-minutes <n>    Same-head debounce window (default 15).
execute/resume flags:
  --step-budget <seconds> Wall-clock budget for the failover chain.
  --timeout <seconds>     Override the per-attempt timeout.
resume flags:
  --execution-file <path> Claude Action execution transcript path.
  --action-outcome <s>    success|failure|timeout|canceled.
  --action-exit-code <n>  Claude Action step exit code.
finalize flags:
  --job-status <s>        success|failure|cancelled|timeout.
  --reason <text>         Failure/cancellation reason.
  --exit-code <n>         Failure exit code.

Exit codes: 0 completed (including non-blocking or blocking verdict), explicit
skip, or success; 1 never used as a transport failure; 2 invalid; 3 execution,
publication, timeout, or cancellation failure; 4 unavailable capability.
`
}

func runCI(ctx context.Context, app *App, args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	if strings.HasPrefix(args[0], "-") {
		app.fail(fmt.Errorf("expected a ci phase, got %q", args[0]))
		return ExitInvalid
	}
	phase := args[0]
	rest := args[1:]
	if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h" || rest[0] == "help") {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	switch phase {
	case "gate":
		return runCIGate(ctx, app, rest)
	case "debounce":
		return runCIDebounce(ctx, app, rest)
	case "prepare":
		return runCIPrepare(ctx, app, rest)
	case "execute":
		return runCIExecute(ctx, app, rest)
	case "resume":
		return runCIResume(ctx, app, rest)
	case "finalize":
		return runCIFinalize(ctx, app, rest)
	default:
		app.fail(fmt.Errorf("unknown ci phase %q", phase))
		return ExitInvalid
	}
}

type ciFlagSpec struct {
	values map[string]bool
	bools  map[string]bool
}

type ciArgs struct {
	values           map[string]string
	bools            map[string]bool
	githubOutput     bool
	githubOutputPath string
}

func parseCIArgs(args []string, spec ciFlagSpec) (ciArgs, error) {
	parsed := ciArgs{
		values: make(map[string]string),
		bools:  make(map[string]bool),
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return ciArgs{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			parsed.bools["help"] = true
			continue
		}
		if !strings.HasPrefix(arg, "--") {
			return ciArgs{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch {
		case name == "help":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ciArgs{}, err
			}
			parsed.bools["help"] = v
		case name == "github-output":
			parsed.githubOutput = true
			if hasEq {
				if strings.TrimSpace(inline) == "" {
					return ciArgs{}, errors.New("--github-output requires a non-empty path")
				}
				parsed.githubOutputPath = strings.TrimSpace(inline)
			} else if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				parsed.githubOutputPath = strings.TrimSpace(args[i])
			}
		case spec.bools[name]:
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ciArgs{}, err
			}
			parsed.bools[name] = v
		case spec.values[name]:
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ciArgs{}, err
			}
			parsed.values[name] = value
		default:
			return ciArgs{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	return parsed, nil
}

func (a *App) ciRunner() *ci.Runner {
	return ci.NewRunner(ci.Options{
		Environ:    a.environ(),
		WorkDir:    a.WorkDir(),
		Home:       a.home(),
		PathEnv:    a.pathEnv(),
		Stdout:     a.Stdout(),
		Stderr:     a.Stderr(),
		HTTPClient: a.opts.HTTPClient,
		Discovery:  a.Discovery(),
		Now:        a.now,
		TempParent: a.opts.TempParent,
		Config:     a.opts.Config,
		Registry:   a.opts.Registry,
		BackendFor: func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, model string, fix ci.FixAuthorization) (review.Backend, error) {
			bs, err := a.backendSettings()
			if err != nil {
				return nil, review.WrapError(review.ClassInvalidRequest, "ci.backend", err)
			}
			fs := fixState{}
			if fix.Requested || fix.Authorized || fix.Grant.AllowFix {
				fs = fixState{enabled: fix.Authorized && fix.Grant.AllowFix, grant: fix.Grant}
			}
			sel := backendSelection{Provider: rp.Name, Model: model}
			return a.backendFactory(cfg, reg, sel, fs, bs)(rp, model)
		},
		ActionPlanner: planClaudeAction,
		ActionFor: func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error) {
			bs, err := a.backendSettings()
			if err != nil {
				return nil, review.WrapError(review.ClassInvalidRequest, "ci.action", err)
			}
			creds := make(map[string]string)
			for _, name := range providerDeclaredEnvNames(rp.Provider) {
				if value, ok := a.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
					creds[name] = value
				}
			}
			binary := rp.Harness.Binary
			if override := bs.binaries[rp.HarnessName]; override != "" {
				binary = override
			}
			adapter, err := claude.New(claude.Options{
				Binary:            binary,
				Home:              a.home(),
				TempParent:        a.opts.TempParent,
				SourceEnv:         a.environ(),
				PathEnv:           a.pathEnv(),
				Credentials:       creds,
				AllowProfileAuth:  bs.allowProfileAuth,
				MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
				MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
			})
			if err != nil {
				return nil, err
			}
			return &engine.ActionBridge{
				Prepare: func(ctx context.Context, request review.ExecutionRequest) (engine.PreparedAction, error) {
					if err := request.Validate(); err != nil {
						return nil, err
					}
					return ciPreparedAction{}, nil
				},
				Resume: func(ctx context.Context, request review.ExecutionRequest, _ engine.PreparedAction, completion engine.ActionCompletion) (review.ExecutionResult, error) {
					return adapter.Finalize(ctx, claude.FinalizeInput{
						Request:         request,
						ExecutionFile:   completion.ExecutionFile,
						Stdout:          completion.Stdout,
						Stderr:          completion.Stderr,
						ExitCode:        completion.ExitCode,
						StdoutTruncated: completion.StdoutTruncated,
						TimedOut:        completion.TimedOut,
						Canceled:        completion.Canceled,
					})
				},
			}, nil
		},
	})
}

type ciPreparedAction struct{}

func (ciPreparedAction) Close() error { return nil }

func planClaudeAction(in ci.ActionPlanInput) (ci.ActionPlan, error) {
	prepared, err := claude.BuildClaudePromptAndArgs(claude.PrepareInput{
		ProjectInstructions:  in.ProjectInstructions,
		PathRules:            in.PathRules,
		Focus:                in.Focus,
		Criteria:             in.Criteria,
		PRNumber:             in.PRNumber,
		AutoFix:              in.AutoFix,
		ReviewMode:           in.ReviewMode,
		LastReviewedSHA:      in.LastReviewedSHA,
		ReviewHead:           in.ReviewHead,
		ReviewBase:           in.ReviewBase,
		Model:                in.Model,
		Effort:               in.Effort,
		GitHubRepository:     in.GitHubRepository,
		GitHubWorkspace:      in.GitHubWorkspace,
		Home:                 in.Home,
		ShellMode:            in.ShellMode,
		AllowedShellCommands: in.AllowedShellCommands,
	})
	if err != nil {
		return ci.ActionPlan{}, err
	}
	prompt := prepared.ClaudePrompt
	args := prepared.ClaudeArgs
	if in.AutoFix {
		// The external Claude Action may edit the checkout, but commits and
		// pushes are runner-controlled after guarded verification. The
		// canonical output contract is already appended by the prompt builder.
		prompt += " Do not commit, push, or change branches; leave your edits in the workspace for runner verification and delivery."
		args = strings.Replace(args, " 'Bash(git push)'", "", 1)
		args = strings.Replace(args, "--disallowedTools ", "--disallowedTools 'Bash(git push)' ", 1)
	}
	return ci.ActionPlan{Prompt: prompt, Args: args}, nil
}

func (a *App) ciValue(parsed ciArgs, name string, envNames ...string) string {
	if value, ok := parsed.values[name]; ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(a.firstEnv(envNames...))
}

func (a *App) ciStateDir(parsed ciArgs) string {
	return a.ciValue(parsed, "state-dir", "MINAO_CI_STATE_DIR", "MINAO_STATE_DIR")
}

func (a *App) ciWorkspace(parsed ciArgs) string {
	return a.ciValue(parsed, "workspace", "GITHUB_WORKSPACE")
}

func (a *App) ciContextValues(parsed ciArgs) (eventName, eventPath, repo, runID string) {
	eventName = a.ciValue(parsed, "event-name", "GITHUB_EVENT_NAME")
	eventPath = a.ciValue(parsed, "event-path", "GITHUB_EVENT_PATH")
	repo = a.ciValue(parsed, "repo", "GITHUB_REPOSITORY")
	runID = a.ciValue(parsed, "run-id", "GITHUB_RUN_ID")
	return
}

func parseOptionalInt(parsed ciArgs, name string) (int, error) {
	raw, ok := parsed.values[name]
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 0 {
		return 0, fmt.Errorf("--%s requires a non-negative integer", name)
	}
	return value, nil
}

func parseOptionalSeconds(parsed ciArgs, name string) (time.Duration, error) {
	raw, ok := parsed.values[name]
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("--%s requires a positive number of seconds", name)
	}
	return time.Duration(seconds) * time.Second, nil
}

func commonCISpec() ciFlagSpec {
	return ciFlagSpec{
		values: map[string]bool{
			"state-dir": true, "trusted-root": true, "policy-root": true, "workspace": true,
			"event-name": true, "event-path": true, "repo": true, "pr": true, "run-id": true,
			"head-sha": true, "workflow-path": true, "window-minutes": true,
			"execution-file": true, "action-outcome": true, "action-exit-code": true,
			"job-status": true, "reason": true, "exit-code": true, "step-budget": true, "timeout": true,
		},
		bools: map[string]bool{"json": true, "resolve-head": true, "repo-context": true},
	}
}

func runCIGate(ctx context.Context, app *App, args []string) int {
	parsed, err := parseCIArgs(args, commonCISpec())
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if parsed.bools["help"] {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	prNumber, err := parseOptionalInt(parsed, "pr")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	eventName, eventPath, repo, runID := app.ciContextValues(parsed)
	result, err := app.ciRunner().Gate(ctx, ci.GateRequest{
		EventName:   eventName,
		EventPath:   eventPath,
		Repository:  repo,
		RunID:       runID,
		PRNumber:    prNumber,
		ResolveHead: parsed.bools["resolve-head"],
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	outputs := [][2]string{
		{"should_run", boolString(result.ShouldRun)},
		{"concurrency_group", result.ConcurrencyGroup},
		{"trigger", result.Trigger},
		{"pr_number", strconv.Itoa(result.PRNumber)},
		{"cancel_in_flight", boolString(result.CancelInFlight)},
	}
	if parsed.bools["resolve-head"] {
		outputs = append(outputs,
			[2]string{"head_sha", result.HeadSHA},
			[2]string{"head_repo", result.HeadRepository},
			[2]string{"fork", boolString(result.Fork)},
			[2]string{"trusted", boolString(result.Trusted)},
			[2]string{"checkout_ref", result.CheckoutRef},
			[2]string{"ref", result.CheckoutRef},
		)
	}
	if err := app.emitCIResult(parsed, result, outputs); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func runCIDebounce(ctx context.Context, app *App, args []string) int {
	parsed, err := parseCIArgs(args, commonCISpec())
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if parsed.bools["help"] {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	prNumber, err := parseOptionalInt(parsed, "pr")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	windowMinutes, err := parseOptionalInt(parsed, "window-minutes")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	eventName, eventPath, repo, runID := app.ciContextValues(parsed)
	result, err := app.ciRunner().Debounce(ctx, ci.DebounceRequest{
		EventName:     eventName,
		EventPath:     eventPath,
		Repository:    repo,
		PRNumber:      prNumber,
		RunID:         runID,
		HeadSHA:       parsed.values["head-sha"],
		WorkflowPath:  parsed.values["workflow-path"],
		WindowMinutes: windowMinutes,
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	outputs := [][2]string{
		{"skip", boolString(result.Skip)},
		{"reason", result.Reason},
	}
	if err := app.emitCIResult(parsed, result, outputs); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func runCIPrepare(ctx context.Context, app *App, args []string) int {
	parsed, err := parseCIArgs(args, commonCISpec())
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if parsed.bools["help"] {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	prNumber, err := parseOptionalInt(parsed, "pr")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	eventName, eventPath, repo, runID := app.ciContextValues(parsed)
	stateDir := app.ciStateDir(parsed)
	trustedRoot := app.ciValue(parsed, "trusted-root", "MINAO_TRUSTED_BUNDLE")
	policyRoot := app.ciValue(parsed, "policy-root", "MINAO_TRUSTED_ROOT")
	workspace := app.ciWorkspace(parsed)
	if strings.TrimSpace(workspace) == "" {
		workspace = app.WorkDir()
	}
	repoContext := false
	if value, ok := parsed.bools["repo-context"]; ok {
		repoContext = value
	} else if enabled, set, err := app.envBoolOptional("MINAO_REPO_CONTEXT"); err != nil {
		app.fail(err)
		return ExitInvalid
	} else if set {
		repoContext = enabled
	}
	result, err := app.ciRunner().Prepare(ctx, ci.PrepareRequest{
		StateDir:          stateDir,
		TrustedRoot:       trustedRoot,
		PolicyRoot:        policyRoot,
		Workspace:         workspace,
		EventName:         eventName,
		EventPath:         eventPath,
		Repository:        repo,
		PRNumber:          prNumber,
		RunID:             runID,
		RepositoryContext: repoContext,
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	fmt.Fprintf(app.Stderr(), "minao ci: review manifest: provider=%s harness=%s model=%s effort=%s auth_mode=%s auto_fix=%t skip=%t prompt_bytes=%d prompt_sha256=%s limitations=%d\n",
		result.Provider, result.Harness, result.Model, result.Effort, result.AuthMode,
		result.AutoFix, result.Skip, result.PromptBytes, result.PromptSHA256, len(result.Limitations))
	if err := app.emitCIResult(parsed, result, prepareOutputs(result)); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func prepareOutputs(result ci.PrepareResult) [][2]string {
	return [][2]string{
		{"state_version", result.StateVersion},
		{"auth_mode", result.AuthMode},
		{"provider", result.Provider},
		{"harness", result.Harness},
		{"model", result.Model},
		{"effort", result.Effort},
		{"auto_fix", boolString(result.AutoFix)},
		{"auto_fix_denied_reason", result.AutoFixDeniedReason},
		{"skip", boolString(result.Skip)},
		{"skip_reason", result.SkipReason},
		{"limitations", strings.Join(result.Limitations, "\n")},
		{"claude_prompt", result.ClaudePrompt},
		{"claude_args", result.ClaudeArgs},
		{"comment_id", intString(result.CommentID)},
	}
}

func runCIExecute(ctx context.Context, app *App, args []string) int {
	return runCIRun(ctx, app, args, false)
}

func runCIResume(ctx context.Context, app *App, args []string) int {
	return runCIRun(ctx, app, args, true)
}

func runCIRun(ctx context.Context, app *App, args []string, resume bool) int {
	parsed, err := parseCIArgs(args, commonCISpec())
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if parsed.bools["help"] {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	stepBudget, err := parseOptionalSeconds(parsed, "step-budget")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	timeoutOverride, err := parseOptionalSeconds(parsed, "timeout")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	actionExitCode, err := parseOptionalInt(parsed, "action-exit-code")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	workspace := app.ciWorkspace(parsed)
	if strings.TrimSpace(workspace) == "" {
		workspace = app.WorkDir()
	}
	req := ci.RunRequest{
		StateDir:        app.ciStateDir(parsed),
		TrustedRoot:     app.ciValue(parsed, "trusted-root", "MINAO_TRUSTED_BUNDLE"),
		PolicyRoot:      app.ciValue(parsed, "policy-root", "MINAO_TRUSTED_ROOT"),
		Workspace:       workspace,
		StepBudget:      stepBudget,
		TimeoutOverride: timeoutOverride,
		ExecutionFile:   parsed.values["execution-file"],
		ActionOutcome:   parsed.values["action-outcome"],
		ActionExitCode:  actionExitCode,
	}
	runner := app.ciRunner()
	var result ci.RunResult
	if resume {
		result, err = runner.Resume(ctx, req)
	} else {
		result, err = runner.Execute(ctx, req)
	}
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	outputs := [][2]string{
		{"phase", result.Phase},
		{"status", result.Status},
		{"verdict", result.Verdict},
		{"published", boolString(result.Published)},
		{"requested_event", result.RequestedEvent},
		{"submitted_event", result.SubmittedEvent},
		{"fallback", boolString(result.Fallback)},
		{"dismissed", strconv.Itoa(result.Dismissed)},
		{"reason", result.Reason},
	}
	if result.Coverage != nil {
		outputs = append(outputs,
			[2]string{"coverage_selected", strconv.Itoa(result.Coverage.Selected)},
			[2]string{"coverage_reviewed", strconv.Itoa(result.Coverage.Reviewed)},
			[2]string{"coverage_excluded", strconv.Itoa(result.Coverage.Excluded)},
			[2]string{"coverage_failed", strconv.Itoa(result.Coverage.Failed)},
			[2]string{"coverage_truncated", strconv.Itoa(result.Coverage.Truncated)},
		)
	}
	if err := app.emitCIResult(parsed, result, outputs); err != nil {
		app.fail(err)
		return ExitExecution
	}
	// A completed blocking verdict is a review outcome, not a transport error.
	return ExitSuccess
}

func runCIFinalize(ctx context.Context, app *App, args []string) int {
	parsed, err := parseCIArgs(args, commonCISpec())
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	if parsed.bools["help"] {
		fmt.Fprint(app.Stdout(), ciUsage())
		return ExitSuccess
	}
	exitCode, err := parseOptionalInt(parsed, "exit-code")
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	workspace := app.ciWorkspace(parsed)
	result, err := app.ciRunner().Finalize(ctx, ci.FinalizeRequest{
		StateDir:  app.ciStateDir(parsed),
		Workspace: workspace,
		JobStatus: parsed.values["job-status"],
		Reason:    parsed.values["reason"],
		ExitCode:  exitCode,
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	outputs := [][2]string{
		{"finalized", boolString(result.Finalized)},
		{"status_kind", result.StatusKind},
		{"comment_id", intString(result.CommentID)},
		{"cleaned", boolString(result.Cleaned)},
	}
	if err := app.emitCIResult(parsed, result, outputs); err != nil {
		app.fail(err)
		return ExitExecution
	}
	return ExitSuccess
}

func (a *App) emitCIResult(parsed ciArgs, result any, outputs [][2]string) error {
	if parsed.bools["json"] {
		encoder := json.NewEncoder(a.Stdout())
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}
	if parsed.githubOutput {
		path := parsed.githubOutputPath
		if path == "" {
			path = a.Getenv("GITHUB_OUTPUT")
		}
		if path == "" {
			return errors.New("--github-output requires GITHUB_OUTPUT or an explicit path")
		}
		if err := appendGitHubOutputs(path, outputs); err != nil {
			return err
		}
		return nil
	}
	for _, pair := range outputs {
		if pair[0] == "claude_prompt" || pair[0] == "claude_args" {
			continue
		}
		if pair[1] == "" {
			continue
		}
		fmt.Fprintf(a.Stdout(), "%s=%s\n", pair[0], pair[1])
	}
	return nil
}

func appendGitHubOutputs(path string, outputs [][2]string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open GITHUB_OUTPUT: %w", err)
	}
	defer f.Close()
	for _, pair := range outputs {
		key := pair[0]
		value := pair[1]
		if strings.ContainsAny(key, "=\r\n\x00") || key == "" {
			return fmt.Errorf("invalid output key %q", key)
		}
		// Heredoc-encode multiline values and any value containing "<<":
		// GITHUB_OUTPUT reserves key<<delimiter for multiline syntax, so
		// encoding both avoids ambiguity for single-line values.
		if !strings.ContainsAny(value, "\r\n") && !strings.Contains(value, "<<") {
			if _, err := fmt.Fprintf(f, "%s=%s\n", key, value); err != nil {
				return err
			}
			continue
		}
		delimiter := "MINAO_EOF"
		for strings.Contains(value, delimiter) {
			delimiter += "_X"
		}
		if _, err := fmt.Fprintf(f, "%s<<%s\n%s\n%s\n", key, delimiter, value, delimiter); err != nil {
			return err
		}
	}
	return f.Close()
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

func intString(value int64) string {
	if value <= 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}
