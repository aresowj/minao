// Package ci implements the reference GitHub Actions bridge phases for
// FreshAyes: gate, debounce, prepare, execute/resume, and finalize. Phases
// exchange a versioned, checksummed, credential-free state file and one durable
// status-comment handle stored in a private temporary directory.
package ci

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/freshayes/internal/engine"
	gitinput "github.com/aresowj/freshayes/internal/input/git"
	"github.com/aresowj/freshayes/internal/integration/github/intake"
	"github.com/aresowj/freshayes/internal/integration/github/publish"
	"github.com/aresowj/freshayes/internal/policy"
	"github.com/aresowj/freshayes/internal/provider"
	"github.com/aresowj/freshayes/internal/review"
	rt "github.com/aresowj/freshayes/internal/runtime"
	"github.com/aresowj/freshayes/internal/workspace"
)

const (
	// MaxEventBytes bounds a GitHub event payload read from disk.
	MaxEventBytes = 8 << 20
	// DefaultStepBudget bounds one chained execute/resume step.
	DefaultStepBudget = 40 * time.Minute
)

// FixAuthorization is the trusted fix state passed to backend construction.
type FixAuthorization struct {
	Requested  bool
	Authorized bool
	Grant      policy.FixGrant
}

// ActionPlanInput is the secret-free input for building Claude composite
// action prompt and argument outputs.
type ActionPlanInput struct {
	PRNumber         string
	AutoFix          bool
	ReviewMode       string
	LastReviewedSHA  string
	ReviewHead       string
	ReviewBase       string
	Model            string
	Effort           string
	GitHubRepository string
	GitHubWorkspace  string
	Home             string
}

// ActionPlan is the prompt/args contract consumed by the bundled Claude
// composite action.
type ActionPlan struct {
	Prompt string `json:"prompt"`
	Args   string `json:"args"`
}

// Options injects host dependencies into a Runner. The CLI composition root
// wires concrete backend and Claude action adapters through BackendFor,
// ActionPlanner, and ActionFor.
type Options struct {
	Environ    []string
	WorkDir    string
	Home       string
	PathEnv    string
	Stdout     io.Writer
	Stderr     io.Writer
	HTTPClient *http.Client
	Discovery  provider.Discovery
	Now        func() time.Time
	TempParent string
	GitPath    string

	Config   *provider.Config
	Registry *provider.Registry

	BackendFor    func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, model string, fix FixAuthorization) (review.Backend, error)
	ActionPlanner func(ActionPlanInput) (ActionPlan, error)
	ActionFor     func(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider) (*engine.ActionBridge, error)
}

// Runner executes CI bridge phases.
type Runner struct {
	opts Options
}

// NewRunner constructs a Runner with safe defaults.
func NewRunner(opts Options) *Runner {
	if opts.Environ == nil {
		opts.Environ = os.Environ()
	} else {
		opts.Environ = append([]string(nil), opts.Environ...)
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	if opts.Stderr == nil {
		opts.Stderr = io.Discard
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Discovery == nil {
		opts.Discovery = provider.NewOSDiscovery()
	}
	return &Runner{opts: opts}
}

// GateRequest carries event data for the pure trigger/concurrency decision.
type GateRequest struct {
	EventName   string
	EventPath   string
	EventData   []byte
	Repository  string
	RunID       string
	PRNumber    int
	ResolveHead bool
}

// GateResult mirrors the workflow gate outputs plus resolved head metadata.
type GateResult struct {
	ShouldRun        bool   `json:"should_run"`
	ConcurrencyGroup string `json:"concurrency_group"`
	Trigger          string `json:"trigger,omitempty"`
	PRNumber         int    `json:"pr_number,omitempty"`
	CancelInFlight   bool   `json:"cancel_in_flight,omitempty"`
	HeadSHA          string `json:"head_sha,omitempty"`
	HeadRepository   string `json:"head_repository,omitempty"`
	Fork             bool   `json:"fork,omitempty"`
	Trusted          bool   `json:"trusted,omitempty"`
	CheckoutRef      string `json:"checkout_ref,omitempty"`
}

// DebounceRequest carries event/API inputs for synchronize debouncing.
type DebounceRequest struct {
	EventName     string
	EventPath     string
	EventData     []byte
	Repository    string
	PRNumber      int
	RunID         string
	HeadSHA       string
	WorkflowPath  string
	WindowMinutes int
}

// DebounceResult is the debounce decision plus its human reason.
type DebounceResult intake.DebounceDecision

// PrepareRequest configures the prepare phase.
type PrepareRequest struct {
	StateDir    string
	TrustedRoot string
	PolicyRoot  string
	Workspace   string
	EventName   string
	EventPath   string
	EventData   []byte
	Repository  string
	PRNumber    int
	RunID       string
}

// PrepareResult is the safe output of the prepare phase.
type PrepareResult struct {
	StateVersion        string `json:"state_version"`
	AuthMode            string `json:"auth_mode"`
	Provider            string `json:"provider,omitempty"`
	Harness             string `json:"harness,omitempty"`
	Model               string `json:"model,omitempty"`
	Effort              string `json:"effort,omitempty"`
	AutoFix             bool   `json:"auto_fix"`
	AutoFixDeniedReason string `json:"auto_fix_denied_reason,omitempty"`
	Skip                bool   `json:"skip"`
	SkipReason          string `json:"skip_reason,omitempty"`
	CommentID           int64  `json:"comment_id,omitempty"`
	ClaudePrompt        string `json:"claude_prompt,omitempty"`
	ClaudeArgs          string `json:"claude_args,omitempty"`
	PromptBytes         int    `json:"prompt_bytes,omitempty"`
	PromptSHA256        string `json:"prompt_sha256,omitempty"`
}

// RunRequest configures execute and resume phases.
type RunRequest struct {
	StateDir        string
	TrustedRoot     string
	PolicyRoot      string
	Workspace       string
	StepBudget      time.Duration
	TimeoutOverride time.Duration
	ExecutionFile   string
	ActionOutcome   string
	ActionExitCode  int
}

// RunResult is the safe summary returned by execute/resume.
type RunResult struct {
	Phase          string `json:"phase"`
	Status         string `json:"status,omitempty"`
	Verdict        string `json:"verdict,omitempty"`
	Published      bool   `json:"published,omitempty"`
	RequestedEvent string `json:"requested_event,omitempty"`
	SubmittedEvent string `json:"submitted_event,omitempty"`
	Fallback       bool   `json:"fallback,omitempty"`
	Dismissed      int    `json:"dismissed,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// FinalizeRequest configures the always-run finalize phase.
type FinalizeRequest struct {
	StateDir  string
	Workspace string
	JobStatus string
	Reason    string
	ExitCode  int
}

// FinalizeResult reports terminal status handling and cleanup.
type FinalizeResult struct {
	Finalized  bool   `json:"finalized"`
	StatusKind string `json:"status_kind,omitempty"`
	CommentID  int64  `json:"comment_id,omitempty"`
	Cleaned    bool   `json:"cleaned"`
}

var effortTokenRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
var runIDTokenRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// Gate evaluates the trigger decision from event data. It performs no network
// I/O unless ResolveHead is requested.
func (r *Runner) Gate(ctx context.Context, req GateRequest) (GateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GateResult{}, wrapContext("ci.gate", err)
	}
	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return GateResult{}, invalid("ci.gate", "event name is required")
	}
	payload, err := r.eventPayload(req.EventPath, req.EventData)
	if err != nil {
		return GateResult{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return GateResult{}, invalid("ci.gate", "%v", err)
	}
	if repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY"))); repo != "" {
		if _, err := intake.RepositoryPath(repo); err != nil {
			return GateResult{}, invalid("ci.gate", "repository: %v", err)
		}
		event.Repository = repo
	}
	if runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID"))); runID != "" {
		event.RunID = runID
	}
	if req.PRNumber > 0 {
		event.IssueNumber = 0
		event.PRNumber = req.PRNumber
	}
	decision := intake.EvaluateGate(event)
	result := GateResult{
		ShouldRun:        decision.ShouldRun,
		ConcurrencyGroup: decision.ConcurrencyGroup,
		Trigger:          decision.Trigger,
		PRNumber:         decision.PRNumber,
		CancelInFlight:   decision.CancelInFlight,
	}
	if !req.ResolveHead {
		return result, nil
	}
	client, err := r.githubClient()
	if err != nil {
		return result, wrapClass(err, review.ClassInvalidRequest, "ci.gate")
	}
	resolved, err := intake.ResolveHead(ctx, client, event.Repository, event)
	if err != nil {
		return result, review.WrapError(review.ClassUnavailable, "ci.gate.head", err)
	}
	result.HeadSHA = resolved.SHA
	result.HeadRepository = resolved.Repository
	result.Fork = resolved.Fork
	result.Trusted = resolved.Trusted
	result.CheckoutRef = resolved.CheckoutRef
	return result, nil
}

// Debounce evaluates the same-head synchronize debounce rule. API lookup
// failures never skip a review.
func (r *Runner) Debounce(ctx context.Context, req DebounceRequest) (DebounceResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	event, err := r.parseEvent(eventName, req.EventPath, req.EventData)
	if err != nil {
		return DebounceResult{}, err
	}
	repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY")))
	if _, err := intake.RepositoryPath(repo); err != nil {
		return DebounceResult{}, invalid("ci.debounce", "repository: %v", err)
	}
	prNumber := req.PRNumber
	if prNumber <= 0 {
		prNumber = event.Number()
	}
	if prNumber <= 0 {
		return DebounceResult{}, invalid("ci.debounce", "PR number is required")
	}
	headSHA := strings.TrimSpace(firstNonEmpty(req.HeadSHA, event.HeadSHA, r.env("PR_REVIEW_HEAD_SHA")))
	runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID")))
	client, err := r.githubClient()
	if err != nil {
		return DebounceResult{}, wrapClass(err, review.ClassInvalidRequest, "ci.debounce")
	}
	window := intake.DefaultDebounceWindow
	if req.WindowMinutes > 0 {
		window = time.Duration(req.WindowMinutes) * time.Minute
	}
	decision := intake.Debounce(ctx, client, intake.ActiveRunQuery{
		Repository:   repo,
		PRNumber:     prNumber,
		SelfRunID:    runID,
		WorkflowPath: req.WorkflowPath,
		Window:       window,
		HeadSHA:      headSHA,
		Now:          r.opts.Now().UTC(),
	})
	return DebounceResult(decision), nil
}

// Prepare resolves the trigger, head, scope, provider route, auto-fix grant,
// action prompt, durable status handle, and credential-free phase state.
func (r *Runner) Prepare(ctx context.Context, req PrepareRequest) (PrepareResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PrepareResult{}, wrapContext("ci.prepare", err)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return PrepareResult{}, err
	}
	trustedRoot, err := cleanAbsPath(req.TrustedRoot, "trusted-root")
	if err != nil {
		return PrepareResult{}, err
	}
	policyRoot, err := cleanAbsPath(req.PolicyRoot, "policy-root")
	if err != nil {
		return PrepareResult{}, err
	}
	workspaceDir, err := cleanAbsPath(firstNonEmpty(req.Workspace, r.opts.WorkDir), "workspace")
	if err != nil {
		return PrepareResult{}, err
	}
	if err := validateTrustedRoots(trustedRoot, policyRoot, workspaceDir, stateDir); err != nil {
		return PrepareResult{}, err
	}
	if err := EnsureStateDir(stateDir); err != nil {
		return PrepareResult{}, err
	}
	if _, err := os.Lstat(StateFilePath(stateDir)); err == nil {
		return PrepareResult{}, invalid("ci.prepare", "state directory already contains phase state")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PrepareResult{}, invalid("ci.prepare", "inspect state directory: %v", err)
	}
	if _, err := os.Lstat(StatusHandlePath(stateDir)); err == nil {
		return PrepareResult{}, invalid("ci.prepare", "state directory already contains a status handle")
	} else if !errors.Is(err, os.ErrNotExist) {
		return PrepareResult{}, invalid("ci.prepare", "inspect state directory: %v", err)
	}

	eventName := strings.TrimSpace(req.EventName)
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return PrepareResult{}, invalid("ci.prepare", "event name is required")
	}
	payload, err := r.eventPayload(req.EventPath, req.EventData)
	if err != nil {
		return PrepareResult{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	}
	repo := strings.TrimSpace(firstNonEmpty(req.Repository, event.Repository, r.env("GITHUB_REPOSITORY")))
	if _, err := intake.RepositoryPath(repo); err != nil {
		return PrepareResult{}, invalid("ci.prepare", "repository: %v", err)
	}
	event.Repository = repo
	runID := strings.TrimSpace(firstNonEmpty(req.RunID, r.env("GITHUB_RUN_ID")))
	event.RunID = runID
	prNumber := req.PRNumber
	if prNumber <= 0 {
		prNumber = event.Number()
	}
	if prNumber <= 0 {
		return PrepareResult{}, invalid("ci.prepare", "PR number is required")
	}
	event.IssueNumber = 0
	event.PRNumber = prNumber

	trigger, err := intake.ResolveTrigger(event)
	if err != nil && eventName == intake.EventWorkflowDispatch && errors.Is(err, intake.ErrUnsupportedProvider) && strings.TrimSpace(event.Dispatch.Provider) != "" {
		// Operator dispatches may explicitly select an opt-in provider profile
		// from the trusted policy registry; the registry validates the name.
		trigger = intake.TriggerResolution{
			PRNumber:         prNumber,
			Trigger:          intake.TriggerManual,
			Provider:         strings.ToLower(strings.TrimSpace(event.Dispatch.Provider)),
			ExplicitProvider: true,
			ModelOverride:    event.Dispatch.ModelOverride,
			EffortOverride:   event.Dispatch.EffortOverride,
			AutoFix:          event.Dispatch.AutoFix,
		}
	} else if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "trigger: %v", err)
	}
	reviewers, err := parseDispatchReviewers(eventName, payload)
	if err != nil {
		return PrepareResult{}, invalid("ci.prepare", "%v", err)
	}
	client, err := r.githubClient()
	if err != nil {
		return PrepareResult{}, wrapClass(err, review.ClassInvalidRequest, "ci.prepare")
	}
	pr, err := intake.FetchPullRequest(ctx, client, repo, prNumber)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.pr", err)
	}
	resolved, err := intake.ResolveHead(ctx, client, repo, event)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.head", err)
	}
	if resolved.SHA != pr.HeadSHA {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.head",
			fmt.Errorf("%w: PR head is %s but event head is %s", ErrHeadMoved, pr.HeadSHA, resolved.SHA))
	}

	state := PhaseState{
		Version:        StateVersion,
		Phase:          PhasePrepared,
		RunID:          runID,
		Repository:     repo,
		PRNumber:       pr.Number,
		Trigger:        trigger.Trigger,
		EventName:      eventName,
		Title:          pr.Title,
		Author:         pr.Author,
		HeadSHA:        pr.HeadSHA,
		BaseSHA:        pr.BaseSHA,
		HeadRef:        pr.HeadRef,
		BaseRef:        pr.BaseRef,
		HeadRepository: pr.HeadRepository,
		Fork:           pr.Fork || resolved.Fork,
		TrustedHead:    pr.TrustedHead() && !pr.Fork && resolved.Trusted,
		Reviewers:      append([]string(nil), reviewers...),
		TrustedRoot:    trustedRoot,
		PolicyRoot:     policyRoot,
		Workspace:      workspaceDir,
		UpdatedAt:      r.nowString(),
	}
	if state.TrustedHead {
		state.CheckoutRef = pr.HeadSHA
	}

	// Fork or untrusted heads are skipped secret-free: no provider/auth
	// resolution, no workspace mutation, no status comment, no model call.
	if !state.TrustedHead {
		state.AuthMode = AuthModeSkip
		state.Phase = PhaseSkipped
		state.SkipReason = "fork or untrusted PR head is not eligible for review"
		state.Scope = ScopeState{HeadSHA: pr.HeadSHA, Skip: true, Reason: state.SkipReason}
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{
			StateVersion: StateVersion,
			AuthMode:     AuthModeSkip,
			Skip:         true,
			SkipReason:   state.SkipReason,
		}, nil
	}

	headNow, err := r.gitOutput(ctx, workspaceDir, nil, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(headNow, state.HeadSHA) {
		return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.workspace",
			errors.New("workspace checkout does not match the resolved same-repository PR head"))
	}

	snapshot, err := r.newSnapshot(ctx, stateDir, workspaceDir, state.HeadSHA, state.BaseSHA)
	if err != nil {
		return PrepareResult{}, err
	}
	defer func() { _ = snapshot.Close() }()
	baseSHA := state.BaseSHA
	if baseSHA == "" {
		resolvedBase, resolveErr := gitinput.ResolveCommit(ctx, snapshot.Dir(), "origin/"+state.BaseRef)
		if resolveErr != nil {
			return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.base", resolveErr)
		}
		baseSHA = resolvedBase
		state.BaseSHA = baseSHA
	}
	eventForScope := gitinput.EventManual
	if eventName == intake.EventPullRequest && event.Action == intake.ActionSynchronize {
		eventForScope = gitinput.EventSynchronize
	}
	lastReviewed := ""
	if eventForScope == gitinput.EventSynchronize {
		if sha, lastErr := intake.LastReviewedSHA(ctx, client, repo, pr.Number); lastErr == nil {
			lastReviewed = sha
		}
	}
	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{})
	if err != nil {
		return PrepareResult{}, err
	}
	scope, err := resolver.Resolve(ctx, gitinput.ScopeRequest{
		HeadSHA:         state.HeadSHA,
		BaseSHA:         baseSHA,
		BaseName:        state.BaseRef,
		Event:           eventForScope,
		LastReviewedSHA: lastReviewed,
	})
	if err != nil {
		return PrepareResult{}, err
	}
	state.Scope = ScopeState{
		Mode:            string(scope.Mode),
		BaseSHA:         scope.BaseSHA,
		HeadSHA:         scope.HeadSHA,
		LastReviewedSHA: scope.LastReviewedSHA,
		MergeBase:       scope.MergeBase,
		BaseMerged:      scope.BaseMerged,
		Skip:            scope.Skip,
		Reason:          scope.Reason,
	}
	if scope.Skip {
		state.AuthMode = AuthModeSkip
		state.Phase = PhaseSkipped
		state.SkipReason = scope.Reason
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{
			StateVersion: StateVersion,
			AuthMode:     AuthModeSkip,
			Skip:         true,
			SkipReason:   scope.Reason,
		}, nil
	}

	explicitSettings, err := r.envSettings(provider.Settings{})
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.config", err)
	}
	cfg, err := r.loadConfig(ctx, policyRoot, workspaceDir, explicitSettings)
	if err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.config", err)
	}
	reg := cfg.Registry
	explicitProvider := ""
	if trigger.ExplicitProvider {
		explicitProvider = trigger.Provider
	}
	selection, err := provider.ResolveProvider(ctx, reg, provider.ResolveInput{
		ExplicitProvider: explicitProvider,
		ExplicitModel:    trigger.ModelOverride,
		RepoProvider:     cfg.Settings.Provider,
		RepoModel:        cfg.Settings.Model,
		Check:            provider.CheckOptions{FreshOpenCode: r.envBool("FRESHAYES_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")},
	}, r.discovery())
	if err != nil {
		class := review.ClassInvalidRequest
		var noUsable *provider.NoUsableProviderError
		if errors.As(err, &noUsable) {
			class = review.ClassUnavailable
		}
		return PrepareResult{}, review.WrapError(class, "ci.prepare.route", err)
	}
	effort := selection.Effort
	effortOverride := ""
	if strings.TrimSpace(cfg.Settings.Effort) != "" {
		effort = strings.TrimSpace(cfg.Settings.Effort)
		effortOverride = effort
	}
	if strings.TrimSpace(trigger.EffortOverride) != "" {
		effort = strings.TrimSpace(trigger.EffortOverride)
		effortOverride = effort
	}
	if len(effort) > 64 || !effortTokenRE.MatchString(effort) {
		return PrepareResult{}, invalid("ci.prepare", "effort override is invalid")
	}
	authMode := AuthModeLocal
	if selection.Harness == "claude" {
		switch {
		case r.env("CLAUDE_CODE_OAUTH_TOKEN") != "":
			authMode = AuthModeOAuth
		case r.env("ANTHROPIC_FEDERATION_RULE_ID") != "":
			authMode = AuthModeWIF
		}
	}
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		if err := validateTrustedComposite(trustedRoot); err != nil {
			return PrepareResult{}, err
		}
	}

	fixRequested := trigger.AutoFix
	state.AutoFixRequested = fixRequested
	grant := policy.FixGrant{}
	if fixRequested {
		meta := policy.PullRequestMetadata{
			HeadRefName:       pr.HeadRef,
			BaseRefName:       pr.BaseRef,
			HeadRefOID:        pr.HeadSHA,
			IsCrossRepository: pr.Fork || !state.TrustedHead,
		}
		var fetchErr error
		grant, fetchErr = workspace.ResolveAutofix(ctx, workspace.AutofixOptions{
			RepoDir:  workspaceDir,
			PRNumber: strconv.Itoa(pr.Number),
			FetchMetadata: func(context.Context) (policy.PullRequestMetadata, error) {
				return meta, nil
			},
			GitPath: r.opts.GitPath,
			Env:     isolatedGitEnv(r.opts.Environ),
			Timeout: 2 * time.Minute,
		})
		if fetchErr != nil {
			if ctx.Err() != nil {
				return PrepareResult{}, wrapContext("ci.prepare.fix", ctx.Err())
			}
			return PrepareResult{}, fetchErr
		}
		if !grant.AllowFix {
			reason := strings.TrimSpace(grant.DenyReason)
			if reason == "" {
				reason = "auto-fix was not authorized for this target"
			}
			state.AutoFix = false
			state.AutoFixDeniedReason = reason
		} else if !policy.BackendFixCapable(selection.Harness) {
			downgraded := policy.ValidateFixForBackend(grant, true, true, selection.Harness)
			state.AutoFix = false
			state.AutoFixDeniedReason = firstNonEmpty(downgraded.DenyReason, "auto-fix is not available for this backend")
			grant = downgraded
		} else {
			state.AutoFix = true
		}
	}
	state.FixGrant = grant
	if state.AutoFix && !grant.AllowFix {
		state.AutoFix = false
		state.AutoFixDeniedReason = firstNonEmpty(grant.DenyReason, "auto-fix was not authorized for this target")
	}

	// Neutralize untrusted workspace config and isolate hooks before the
	// Claude composite action runs in the checkout. Local backends use the
	// isolated snapshot instead.
	var restoreHooksOnError bool
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		hooks, hookErr := workspace.IsolateHooks(ctx, workspace.HookIsolationOptions{
			RepoDir:  workspaceDir,
			HooksDir: filepath.Join(stateDir, "empty-hooks"),
			GitPath:  r.opts.GitPath,
			Env:      isolatedGitEnv(r.opts.Environ),
			Timeout:  30 * time.Second,
		})
		if hookErr != nil {
			return PrepareResult{}, hookErr
		}
		prior, hadPrior := hooks.Prior()
		state.Hooks = HooksState{
			Captured:  hooks.Captured(),
			HadPrior:  hadPrior,
			PriorPath: prior,
			Isolated:  hooks.Active(),
		}
		restoreHooksOnError = true
		if err := neutralizeWorkspaceConfig(ctx, r, workspaceDir); err != nil {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
			return PrepareResult{}, err
		}
		if state.AutoFix {
			if downgraded, setupErr := r.prepareActionFixCheckout(ctx, stateDir, workspaceDir, grant); setupErr != nil {
				_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
				return PrepareResult{}, setupErr
			} else if !downgraded.AllowFix {
				grant = downgraded
				state.FixGrant = grant
				state.AutoFix = false
				state.AutoFixDeniedReason = firstNonEmpty(grant.DenyReason, "auto-fix could not be prepared")
			}
		}
	}

	state.Provider = selection.Provider
	state.Harness = selection.Harness
	state.Model = selection.Model
	state.Effort = effort
	state.EffortOverride = effortOverride
	state.AuthMode = authMode
	state.Request = review.ReviewRequest{
		ID:           fmt.Sprintf("freshayes-pr-%d-%s", pr.Number, state.HeadSHA[:12]),
		Repository:   repo,
		Subject:      fmt.Sprintf("pull request #%d", pr.Number),
		Title:        pr.Title,
		Instructions: defaultReviewInstructions(pr.Number),
		Metadata: map[string]string{
			"input_mode": "pr",
			"pr_number":  strconv.Itoa(pr.Number),
			"trigger":    state.Trigger,
		},
	}
	if err := state.Request.Validate(); err != nil {
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.request", err)
	}

	prepareResult := PrepareResult{
		StateVersion:        StateVersion,
		AuthMode:            authMode,
		Provider:            state.Provider,
		Harness:             state.Harness,
		Model:               state.Model,
		Effort:              state.Effort,
		AutoFix:             state.AutoFix,
		AutoFixDeniedReason: state.AutoFixDeniedReason,
		Skip:                false,
	}
	if authMode == AuthModeOAuth || authMode == AuthModeWIF {
		if r.opts.ActionPlanner == nil {
			return PrepareResult{}, review.WrapError(review.ClassUnavailable, "ci.prepare.action", errors.New("Claude action planner is not configured"))
		}
		plan, planErr := r.opts.ActionPlanner(ActionPlanInput{
			PRNumber:         strconv.Itoa(pr.Number),
			AutoFix:          state.AutoFix,
			ReviewMode:       state.Scope.Mode,
			LastReviewedSHA:  state.Scope.LastReviewedSHA,
			ReviewHead:       state.HeadSHA,
			ReviewBase:       state.Scope.BaseSHA,
			Model:            state.Model,
			Effort:           state.Effort,
			GitHubRepository: repo,
			GitHubWorkspace:  workspaceDir,
			Home:             r.opts.Home,
		})
		if planErr != nil {
			if restoreHooksOnError {
				_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
			}
			return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.action", planErr)
		}
		// The action runs outside the normal engine prompt composer.
		if cfg.ProjectInstructions != "" {
			plan.Prompt += "\n\n## Trusted Project Instructions\n\n" + cfg.ProjectInstructions
		}
		prepareResult.ClaudePrompt = plan.Prompt
		prepareResult.ClaudeArgs = plan.Args
		prepareResult.PromptBytes = len(plan.Prompt)
		prepareResult.PromptSHA256 = sha256Hex(plan.Prompt)
	}

	// Persist prepared state before creating the status comment, then save the
	// durable handle immediately after creation.
	state.Finalized = false
	if err := r.saveCheckedState(stateDir, &state, client); err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
		}
		return PrepareResult{}, err
	}
	meta := publish.RunMetadata{
		Provider:       state.Provider,
		Harness:        state.Harness,
		Model:          state.Model,
		Effort:         state.Effort,
		WorkflowRunURL: r.workflowRunURL(repo, runID),
	}
	notes := r.statusNotes(&state)
	writer, err := publish.NewStatusWriter(publish.StatusWriterOptions{
		Client:     client,
		Repository: state.Repository,
		PRNumber:   state.PRNumber,
		Metadata:   meta,
	})
	if err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
		}
		return PrepareResult{}, review.WrapError(review.ClassInvalidRequest, "ci.prepare.status", err)
	}
	if err := writer.Finalize(ctx, publish.StatusReport{
		Kind:     publish.StatusInProgress,
		Metadata: meta,
		Notes:    notes,
	}, ""); err != nil {
		if restoreHooksOnError {
			_ = r.restoreWorkspaceHooks(context.Background(), stateDir, workspaceDir, state.Hooks)
		}
		return PrepareResult{}, err
	}
	handle := writer.Handle()
	if handle.CommentID <= 0 {
		return PrepareResult{}, review.WrapError(review.ClassInternal, "ci.prepare.status", errors.New("status comment creation returned no handle"))
	}
	if err := SaveStatusHandle(stateDir, handle); err != nil {
		return PrepareResult{}, err
	}
	state.StatusHandleWritten = true
	state.UpdatedAt = r.nowString()
	if err := r.saveCheckedState(stateDir, &state, client); err != nil {
		return PrepareResult{}, err
	}
	prepareResult.CommentID = handle.CommentID
	return prepareResult, nil
}

// Execute runs the local (non-action) review chain, publishes through one
// durable status handle, and pushes guarded snapshot fixes after publication.
func (r *Runner) Execute(ctx context.Context, req RunRequest) (RunResult, error) {
	return r.runPhase(ctx, req, false)
}

// Resume finalizes an OAuth/WIF Claude composite execution through Go,
// including provider failover through local backends and publication.
func (r *Runner) Resume(ctx context.Context, req RunRequest) (RunResult, error) {
	return r.runPhase(ctx, req, true)
}

func (r *Runner) runPhase(ctx context.Context, req RunRequest, actionMode bool) (RunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	phase := "execute"
	if actionMode {
		phase = "resume"
	}
	if err := ctx.Err(); err != nil {
		return RunResult{Phase: phase}, wrapContext("ci."+phase, err)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	state, err := LoadState(StateFilePath(stateDir))
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	if err := validateRunPaths(stateDir, &state, req.TrustedRoot, req.PolicyRoot, req.Workspace); err != nil {
		return RunResult{Phase: phase}, err
	}
	if state.SkipReason != "" || state.AuthMode == AuthModeSkip || state.Phase == PhaseSkipped {
		return RunResult{Phase: phase, Reason: state.SkipReason}, invalid("ci."+phase, "prepared state is skipped and cannot execute")
	}
	if state.Finalized || state.Phase == PhaseCompleted || state.Phase == PhaseFailed || state.Phase == PhaseCanceled {
		return RunResult{Phase: phase, Reason: "phase state is already terminal"}, invalid("ci."+phase, "review phase was already finalized")
	}
	if actionMode {
		if state.AuthMode != AuthModeOAuth && state.AuthMode != AuthModeWIF {
			return RunResult{Phase: phase}, invalid("ci.resume", "prepared auth mode %q does not use the Claude action path", state.AuthMode)
		}
	} else if state.AuthMode != AuthModeLocal {
		return RunResult{Phase: phase}, invalid("ci.execute", "prepared auth mode %q does not use the local execution path", state.AuthMode)
	}
	client, err := r.githubClient()
	if err != nil {
		return RunResult{Phase: phase}, wrapClass(err, review.ClassInvalidRequest, "ci."+phase)
	}
	// Delayed SHA changes must fail closed before any model work or publication.
	// A successful Claude auto-fix action is the one expected writer; allow the
	// PR head to advance only to a pushed commit descended from the prepared
	// head and checked out as the workspace HEAD.
	live, err := intake.FetchPullRequest(ctx, client, state.Repository, state.PRNumber)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci."+phase+".head", err)
	}
	actionSucceeded := false
	if actionMode {
		outcome := strings.ToLower(strings.TrimSpace(req.ActionOutcome))
		actionSucceeded = outcome == "" || outcome == "success"
	}
	expectedHeadSHA := state.HeadSHA
	if live.HeadSHA != state.HeadSHA {
		var verifyErr error
		if actionMode && state.AutoFix && state.FixGrant.AllowFix && actionSucceeded {
			verifyErr = r.verifyPushedFixHead(ctx, state.Workspace, state.HeadSHA, live.HeadSHA)
		} else {
			verifyErr = errors.New("head advanced without an eligible successful auto-fix action")
		}
		if verifyErr != nil {
			reason := fmt.Sprintf("PR head moved from %s to %s; review was not run", state.HeadSHA, live.HeadSHA)
			r.markFailure(ctx, stateDir, &state, publish.StatusFailed, reason, 3)
			headErr := fmt.Errorf("%w: %s", ErrHeadMoved, reason)
			if actionMode && state.AutoFix && actionSucceeded {
				headErr = fmt.Errorf("%w (auto-fix head check: %v)", headErr, verifyErr)
			}
			return RunResult{Phase: phase, Status: "failed", Reason: reason},
				review.WrapError(review.ClassUnavailable, "ci."+phase+".head", headErr)
		}
		expectedHeadSHA = live.HeadSHA
	}

	explicitSettings, err := r.envSettings(provider.Settings{
		Provider: state.Provider,
		Model:    state.Model,
		Effort:   state.Effort,
	})
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".config", err)
	}
	cfg, err := r.loadConfig(ctx, state.PolicyRoot, state.Workspace, explicitSettings)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".config", err)
	}
	reg := cfg.Registry.Clone()
	rp, err := reg.ValidateProvider(state.Provider)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".route", err)
	}
	if rp.HarnessName != state.Harness {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".route",
			fmt.Errorf("prepared harness %q no longer matches provider %q", state.Harness, state.Provider))
	}
	if state.EffortOverride != "" {
		for name, entry := range reg.Providers {
			entry.Effort = state.EffortOverride
			reg.Providers[name] = entry
		}
	}

	snapshot, source, err := r.buildPhaseSource(ctx, stateDir, &state)
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	defer func() { _ = snapshot.Close() }()

	// Validate any action-mode fix checkout target before running.
	if actionMode && state.AutoFix {
		head, headErr := r.gitOutput(ctx, state.Workspace, nil, "rev-parse", "HEAD")
		if headErr != nil || !strings.EqualFold(head, expectedHeadSHA) {
			return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci.resume.fix",
				errors.New("auto-fix workspace is not at the vetted PR head"))
		}
	}

	fixAuth := FixAuthorization{Requested: state.AutoFixRequested, Authorized: false, Grant: state.FixGrant}
	if !actionMode && state.AutoFix && state.FixGrant.AllowFix {
		enabledGrant, enableErr := snapshot.EnableFix(ctx, workspace.FixRequest{
			Requested:  true,
			Authorized: true,
			BackendID:  state.Harness,
			Grant:      state.FixGrant,
		})
		if enableErr != nil {
			if ctx.Err() != nil {
				return RunResult{Phase: phase}, wrapContext("ci."+phase+".fix", ctx.Err())
			}
			return RunResult{Phase: phase}, enableErr
		}
		if enabledGrant.AllowFix && snapshot.FixEnabled() {
			state.FixGrant = enabledGrant
			fixAuth.Authorized = true
		} else {
			reason := firstNonEmpty(snapshot.DenyReason(), enabledGrant.DenyReason, "auto-fix could not be enabled")
			state.AutoFix = false
			state.FixGrant = enabledGrant
			state.AutoFixDeniedReason = reason
			fixAuth.Grant = enabledGrant
		}
	} else if actionMode && state.AutoFix && state.FixGrant.AllowFix {
		// The Claude composite action runs in the workspace; Go only resumes
		// and publishes its evidence, so fallback providers stay read-only.
		fixAuth.Authorized = false
	}

	handlePath := StatusHandlePath(stateDir)
	handle, err := publish.LoadStatusHandle(handlePath)
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".status", err)
	}
	meta := publish.RunMetadata{
		Provider:       state.Provider,
		Harness:        state.Harness,
		Model:          state.Model,
		Effort:         state.Effort,
		WorkflowRunURL: r.workflowRunURL(state.Repository, state.RunID),
	}
	pub, err := publish.NewPublisher(publish.PublisherOptions{
		Client:          client,
		Repository:      state.Repository,
		PRNumber:        state.PRNumber,
		ExpectedHeadSHA: expectedHeadSHA,
		Metadata:        meta,
		StatusHandle:    handle,
		Reviewers:       append([]string(nil), state.Reviewers...),
		Trigger:         state.Trigger,
		Actor:           r.env("GITHUB_ACTOR"),
	})
	if err != nil {
		return RunResult{Phase: phase}, review.WrapError(review.ClassInvalidRequest, "ci."+phase+".publish", err)
	}
	wrappedPub := &ciPublisher{pub: pub}
	observer := r.newObserver()

	engineOpts := engine.Options{
		Registry:    reg,
		Discovery:   r.discovery(),
		Source:      source,
		BackendFor:  r.backendResolver(cfg, reg, &state, &fixAuth),
		Publisher:   wrappedPub,
		Diagnostics: r.opts.Stderr,
		Observer:    observer,
		Prompt:      engine.PromptOptions{ProjectInstructions: cfg.ProjectInstructions},
	}
	if actionMode {
		if r.opts.ActionFor == nil {
			return RunResult{Phase: phase}, review.WrapError(review.ClassUnavailable, "ci.resume.action", errors.New("Claude action bridge is not configured"))
		}
		bridge, bridgeErr := r.opts.ActionFor(cfg, reg, rp)
		if bridgeErr != nil {
			return RunResult{Phase: phase}, bridgeErr
		}
		engineOpts.Action = bridge
		engineOpts.Worktree = actionWorktreeChecker{primary: snapshot.Dir(), extra: state.Workspace, extraHeadOID: expectedHeadSHA}
	}
	eng, err := engine.New(engineOpts)
	if err != nil {
		return RunResult{Phase: phase}, err
	}
	stepBudget := req.StepBudget
	if stepBudget == 0 && actionMode {
		stepBudget = DefaultStepBudget
	} else if stepBudget == 0 {
		if raw := strings.TrimSpace(r.env("FRESHAYES_STEP_DEADLINE_SECONDS")); raw != "" {
			if seconds, convErr := strconv.Atoi(raw); convErr == nil && seconds > 0 {
				stepBudget = time.Duration(seconds) * time.Second
			}
		}
	}
	runOpts := engine.RunOptions{
		ExplicitProvider: state.Provider,
		ExplicitModel:    state.Model,
		Check:            provider.CheckOptions{FreshOpenCode: r.envBool("FRESHAYES_FRESH_OPENCODE", "PR_REVIEW_FRESH_OPENCODE")},
		StepBudget:       stepBudget,
		TimeoutOverride:  req.TimeoutOverride,
		AuthorizePublish: true,
		AutoFix:          !actionMode && state.AutoFix && snapshot.FixEnabled(),
		FixAuthorized:    !actionMode && fixAuth.Authorized,
		FixGrant:         state.FixGrant,
	}
	if actionMode {
		completion, compErr := actionCompletion(req)
		if compErr != nil {
			return RunResult{Phase: phase}, compErr
		}
		runOpts.ActionCompletion = &completion
	}

	outcome, runErr := eng.Run(ctx, state.Request, runOpts, observer)
	runResult := RunResult{
		Phase:          phase,
		Published:      outcome.Published,
		Verdict:        string(outcome.Result.Verdict),
		Status:         string(outcome.Result.Status),
		RequestedEvent: string(wrappedPub.outcome.RequestedEvent),
		SubmittedEvent: string(wrappedPub.outcome.SubmittedEvent),
		Fallback:       wrappedPub.outcome.Fallback,
		Dismissed:      wrappedPub.outcome.Dismissed,
	}
	if runErr == nil && outcome.Result.Status == review.StatusCompleted {
		if !actionMode && state.AutoFix && snapshot.FixEnabled() {
			changes, changesErr := snapshot.Changes(ctx)
			if changesErr == nil && !changes.Empty() {
				if pushErr := snapshot.Push(ctx); pushErr != nil {
					r.markFinish(stateDir, &state, PhaseFailed, &ResultState{
						Status:   string(review.StatusFailed),
						Verdict:  string(outcome.Result.Verdict),
						ExitCode: engine.ExitCodeFor(pushErr),
						Reason:   safeMessage(pushErr, r.secretValues()),
					}, wrappedPub.statusUpdated())
					return runResult, pushErr
				}
			}
		}
		state.Phase = PhaseCompleted
		state.Finalized = true
		state.Result = &ResultState{
			Status:         string(outcome.Result.Status),
			Verdict:        string(outcome.Result.Verdict),
			Published:      outcome.Published,
			RequestedEvent: runResult.RequestedEvent,
			SubmittedEvent: runResult.SubmittedEvent,
			Fallback:       runResult.Fallback,
			Dismissed:      runResult.Dismissed,
		}
		state.FixGrant = fixAuth.Grant
		if err := r.saveCheckedState(stateDir, &state, client); err != nil {
			return runResult, err
		}
		return runResult, nil
	}

	reason := safeMessage(firstError(runErr, context.Canceled), r.secretValues())
	if runErr == nil {
		reason = "review did not complete"
	}
	finalized := wrappedPub.statusUpdated()
	if ctx.Err() != nil || errors.Is(runErr, context.Canceled) || review.ErrorClassOf(runErr) == review.ClassCanceled {
		if !finalized {
			r.markFinish(stateDir, &state, PhaseCanceled, &ResultState{
				Status:   string(review.StatusFailed),
				ExitCode: engine.ExitCodeFor(runErr),
				Reason:   reason,
			}, false)
			return runResult, firstError(runErr, review.WrapError(review.ClassCanceled, "ci."+phase, context.Canceled))
		}
		r.markFinish(stateDir, &state, PhaseCanceled, &ResultState{
			Status:   string(review.StatusFailed),
			ExitCode: engine.ExitCodeFor(runErr),
			Reason:   reason,
		}, true)
		return runResult, firstError(runErr, review.WrapError(review.ClassCanceled, "ci."+phase, context.Canceled))
	}
	if !finalized && state.StatusHandleWritten {
		updateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := r.updateStatusTerminal(updateCtx, stateDir, &state, publish.StatusFailed, reason, engine.ExitCodeFor(runErr))
		cancel()
		if err == nil {
			finalized = true
		}
	}
	state.Phase = PhaseFailed
	state.Finalized = finalized
	state.FixGrant = fixAuth.Grant
	state.Result = &ResultState{
		Status:   string(review.StatusFailed),
		ExitCode: engine.ExitCodeFor(runErr),
		Reason:   reason,
	}
	_ = r.saveCheckedState(stateDir, &state, client)
	if runErr == nil {
		runErr = review.WrapError(review.ClassIncomplete, "ci."+phase, errors.New("review did not complete"))
	}
	return runResult, runErr
}

type ciPublisher struct {
	pub     *publish.Publisher
	outcome publish.PublishOutcome
	called  bool
	err     error
}

func (p *ciPublisher) Publish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult) error {
	if p == nil || p.pub == nil {
		return review.WrapError(review.ClassPublish, "ci.publish", errors.New("publisher is not configured"))
	}
	out, err := p.pub.PublishWithOutcome(ctx, request, result)
	p.called = true
	p.outcome = out
	p.err = err
	return err
}

func (p *ciPublisher) statusUpdated() bool {
	if p == nil {
		return false
	}
	return p.outcome.StatusUpdated || p.outcome.ReviewSubmitted
}

// Finalize writes a terminal status when needed, restores workspace hooks,
// and removes the temporary state/snapshot roots. It never approves.
func (r *Runner) Finalize(ctx context.Context, req FinalizeRequest) (FinalizeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	jobStatusInput := strings.ToLower(strings.TrimSpace(firstNonEmpty(req.JobStatus, r.env("FRESHAYES_CI_JOB_STATUS"), "failure")))
	switch jobStatusInput {
	case "success", "failure", "failed", "cancelled", "canceled", "timeout", "timed_out", "skipped":
	default:
		return FinalizeResult{}, invalid("ci.finalize", "unsupported job status %q", req.JobStatus)
	}
	stateDir, err := cleanAbsPath(req.StateDir, "state-dir")
	if err != nil {
		return FinalizeResult{}, err
	}
	workspaceDir := strings.TrimSpace(req.Workspace)
	if workspaceDir != "" {
		if abs, absErr := cleanAbsPath(workspaceDir, "workspace"); absErr == nil {
			workspaceDir = abs
		} else {
			return FinalizeResult{}, absErr
		}
	}
	statePath := StateFilePath(stateDir)
	_, stateErr := os.Lstat(statePath)
	if errors.Is(stateErr, os.ErrNotExist) {
		// A status handle without state is only possible after an interrupted
		// prepare; update it as failed rather than leaving it in progress.
		if handle, loadErr := LoadStatusHandle(stateDir); loadErr == nil && handle.CommentID > 0 {
			repo, prNumber := r.eventIdentity()
			if repo != "" && prNumber > 0 {
				if client, clientErr := r.githubClient(); clientErr == nil {
					writer, writerErr := publish.NewStatusWriter(publish.StatusWriterOptions{
						Client:     client,
						Repository: repo,
						PRNumber:   prNumber,
						Handle:     handle,
					})
					if writerErr == nil {
						_ = writer.Finalize(ctx, publish.StatusReport{
							Kind:     publish.StatusFailed,
							Reason:   "review state was unavailable",
							ExitCode: r.intEnv("FRESHAYES_CI_EXIT_CODE", 3),
						}, "")
					}
				}
			}
		}
		cleaned := r.cleanupStateDir(stateDir, workspaceDir)
		return FinalizeResult{Finalized: false, Cleaned: cleaned}, nil
	}
	if stateErr != nil {
		return FinalizeResult{}, stateErr
	}
	state, err := LoadState(statePath)
	if err != nil {
		return FinalizeResult{}, err
	}
	if workspaceDir != "" && state.Workspace != "" && workspaceDir != state.Workspace {
		return FinalizeResult{}, invalid("ci.finalize", "workspace does not match prepared state")
	}
	if workspaceDir == "" {
		workspaceDir = state.Workspace
	}
	result := FinalizeResult{}
	jobStatus := jobStatusInput
	finalizeCtx := ctx
	var cancel context.CancelFunc
	if finalizeCtx == nil || finalizeCtx.Err() != nil {
		finalizeCtx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	} else {
		finalizeCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	defer cancel()

	switch {
	case state.AuthMode == AuthModeSkip || state.SkipReason != "":
		kind := publish.StatusSkipped
		reason := firstNonEmpty(state.SkipReason, state.Scope.Reason, "review skipped")
		result.StatusKind = string(kind)
		if state.TrustedHead && state.Trigger != intake.TriggerSynchronize {
			if client, clientErr := r.githubClient(); clientErr == nil {
				writer, writerErr := publish.NewStatusWriter(publish.StatusWriterOptions{
					Client:     client,
					Repository: state.Repository,
					PRNumber:   state.PRNumber,
				})
				if writerErr == nil {
					if err := writer.Finalize(finalizeCtx, publish.StatusReport{Kind: kind, Reason: reason}, ""); err != nil {
						result.Cleaned = r.cleanupStateDir(stateDir, workspaceDir)
						return result, err
					}
					result.CommentID = writer.Handle().CommentID
				}
			}
		}
		result.Finalized = true
	case state.Finalized:
		result.Finalized = true
		if state.Result != nil {
			result.StatusKind = state.Result.Status
		}
	default:
		kind := publish.StatusFailed
		reason := strings.TrimSpace(req.Reason)
		exitCode := req.ExitCode
		switch jobStatus {
		case "cancelled", "canceled":
			kind = publish.StatusCancelled
			if reason == "" {
				reason = "review canceled"
			}
		case "timeout", "timed_out":
			kind = publish.StatusTimedOut
			if reason == "" {
				reason = "review timed out"
			}
			if exitCode == 0 {
				exitCode = 124
			}
		case "success", "skipped":
			kind = publish.StatusFailed
			if reason == "" {
				reason = "review did not complete"
			}
		default:
			kind = publish.StatusFailed
			if reason == "" {
				reason = "review failed"
			}
		}
		if state.StatusHandleWritten {
			if err := r.updateStatusTerminal(finalizeCtx, stateDir, &state, kind, reason, exitCode); err != nil {
				result.Cleaned = r.cleanupStateDir(stateDir, workspaceDir)
				return result, err
			}
		}
		result.Finalized = true
		result.StatusKind = string(kind)
	}

	var restoreErr error
	if state.Hooks.Captured && workspaceDir != "" {
		restoreErr = r.restoreWorkspaceHooks(finalizeCtx, stateDir, workspaceDir, state.Hooks)
	}
	cleaned := r.cleanupStateDir(stateDir, workspaceDir)
	result.Cleaned = cleaned
	if restoreErr != nil {
		return result, restoreErr
	}
	if !cleaned {
		return result, review.WrapError(review.ClassInternal, "ci.finalize", errors.New("failed to remove temporary state directory"))
	}
	return result, nil
}

func (r *Runner) cleanupStateDir(stateDir, workspaceDir string) bool {
	if stateDir == "" {
		return true
	}
	if workspaceDir != "" && pathWithin(stateDir, workspaceDir) {
		return false
	}
	if err := os.RemoveAll(stateDir); err != nil {
		return false
	}
	return true
}

func (r *Runner) markFailure(ctx context.Context, stateDir string, state *PhaseState, kind publish.StatusKind, reason string, exitCode int) {
	if state == nil {
		return
	}
	finalized := false
	if state.StatusHandleWritten {
		updateCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := r.updateStatusTerminal(updateCtx, stateDir, state, kind, reason, exitCode); err == nil {
			finalized = true
		}
		cancel()
	}
	state.Phase = PhaseFailed
	state.Finalized = finalized
	state.Result = &ResultState{
		Status:   string(review.StatusFailed),
		ExitCode: exitCode,
		Reason:   reason,
	}
	state.UpdatedAt = r.nowString()
	path := StateFilePath(stateDir)
	_ = SaveState(path, state)
}

func (r *Runner) markFinish(stateDir string, state *PhaseState, phase StatePhase, resultState *ResultState, finalized bool) {
	if state == nil {
		return
	}
	state.Phase = phase
	state.Finalized = finalized
	state.Result = resultState
	state.UpdatedAt = r.nowString()
	_ = SaveState(StateFilePath(stateDir), state)
}

func (r *Runner) updateStatusTerminal(ctx context.Context, stateDir string, state *PhaseState, kind publish.StatusKind, reason string, exitCode int) error {
	handle, err := publish.LoadStatusHandle(StatusHandlePath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	client, err := r.githubClient()
	if err != nil {
		return wrapClass(err, review.ClassInvalidRequest, "ci.status")
	}
	writer, err := publish.NewStatusWriter(publish.StatusWriterOptions{
		Client:     client,
		Repository: state.Repository,
		PRNumber:   state.PRNumber,
		Handle:     handle,
		Metadata: publish.RunMetadata{
			Provider:       state.Provider,
			Harness:        state.Harness,
			Model:          state.Model,
			Effort:         state.Effort,
			WorkflowRunURL: r.workflowRunURL(state.Repository, state.RunID),
		},
	})
	if err != nil {
		return err
	}
	return writer.Finalize(ctx, publish.StatusReport{
		Kind:     kind,
		ExitCode: exitCode,
		Reason:   safeMessage(errors.New(reason), r.secretValues()),
		Notes:    r.statusNotes(state),
	}, "")
}

func (r *Runner) statusNotes(state *PhaseState) []string {
	if state == nil || !state.AutoFixRequested || state.AutoFix {
		return nil
	}
	reason := strings.TrimSpace(state.AutoFixDeniedReason)
	if reason == "" {
		reason = "auto-fix was not authorized for this target"
	}
	reason = safeMessage(errors.New(reason), r.secretValues())
	return []string{fmt.Sprintf("- **Auto-Fix:** skipped (`--fix` is unavailable: %s). This was a read-only review.", reason)}
}

func (r *Runner) saveCheckedState(stateDir string, state *PhaseState, _ *intake.Client) error {
	state.UpdatedAt = r.nowString()
	if err := validateStateHasNoSecrets(state, r.secretValues()); err != nil {
		return err
	}
	return SaveState(StateFilePath(stateDir), state)
}

func (r *Runner) backendResolver(cfg provider.Config, reg *provider.Registry, state *PhaseState, fix *FixAuthorization) func(provider.ResolvedProvider) (review.Backend, error) {
	return func(rp provider.ResolvedProvider) (review.Backend, error) {
		if r.opts.BackendFor == nil {
			return nil, review.WrapError(review.ClassUnavailable, "ci.backend", errors.New("backend factory is not configured"))
		}
		model := rp.Provider.Model
		if rp.Name == state.Provider {
			model = state.Model
		}
		auth := FixAuthorization{}
		if fix != nil {
			auth = *fix
		}
		backend, err := r.opts.BackendFor(cfg, reg, rp, model, auth)
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, review.WrapError(review.ClassUnavailable, "ci.backend", fmt.Errorf("no backend configured for provider %q", rp.Name))
		}
		return backend, nil
	}
}

func (r *Runner) buildPhaseSource(ctx context.Context, stateDir string, state *PhaseState) (*workspace.Snapshot, *ciScopeSource, error) {
	snapshot, err := r.newSnapshot(ctx, stateDir, state.Workspace, state.HeadSHA, state.BaseSHA)
	if err != nil {
		return nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = snapshot.Close()
		}
	}()
	event := gitinput.EventManual
	if state.Trigger == intake.TriggerSynchronize {
		event = gitinput.EventSynchronize
	}
	resolver, err := gitinput.NewScopeResolver(snapshot.Dir(), gitinput.DiffOptions{})
	if err != nil {
		return nil, nil, err
	}
	scope, err := resolver.Resolve(ctx, gitinput.ScopeRequest{
		HeadSHA:         state.HeadSHA,
		BaseSHA:         state.BaseSHA,
		BaseName:        state.BaseRef,
		Event:           event,
		LastReviewedSHA: state.Scope.LastReviewedSHA,
	})
	if err != nil {
		return nil, nil, err
	}
	if string(scope.Mode) != state.Scope.Mode || scope.BaseSHA != state.Scope.BaseSHA || scope.HeadSHA != state.Scope.HeadSHA || scope.Skip != state.Scope.Skip {
		return nil, nil, review.WrapError(review.ClassUnavailable, "ci.scope", errors.New("review scope no longer matches prepared phase state"))
	}
	source := &ciScopeSource{scope: scope, workspace: snapshot.Dir()}
	ok = true
	return snapshot, source, nil
}

type ciScopeSource struct {
	scope     gitinput.ScopeResult
	workspace string
}

func (s *ciScopeSource) Collect(ctx context.Context, req review.ReviewRequest) (review.ReviewContext, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return review.ReviewContext{}, wrapContext("ci.source", err)
		}
	}
	files := "(no reviewable changes)"
	if len(s.scope.Changes.Files) > 0 {
		files = strings.Join(s.scope.Changes.Files, "\n")
	}
	collected := review.ReviewContext{
		Workspace: s.workspace,
		Git: &review.GitScope{
			BaseSHA: s.scope.BaseSHA,
			HeadSHA: s.scope.HeadSHA,
		},
	}
	collected.Text = append(collected.Text, review.LabeledText{Label: "git:changed-files", Text: files})
	if s.scope.Changes.Stat != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:stat", Text: s.scope.Changes.Stat})
	}
	if s.scope.Changes.Diff != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "git:diff", Text: s.scope.Changes.Diff})
	}
	if strings.TrimSpace(req.Title) != "" {
		collected.Text = append(collected.Text, review.LabeledText{Label: "pr:title", Text: req.Title})
	}
	if err := collected.Validate(); err != nil {
		return review.ReviewContext{}, err
	}
	return collected, nil
}

type actionWorktreeChecker struct {
	primary      string
	extra        string
	extraHeadOID string
}

func (c actionWorktreeChecker) CheckWorktree(ctx context.Context, dir, expectedHeadOID string) (engine.WorktreeState, error) {
	check := func(root, expected string) (engine.WorktreeState, error) {
		if strings.TrimSpace(root) == "" {
			return engine.WorktreeState{Clean: true}, nil
		}
		changes, err := workspace.DetectChanges(ctx, root, expected)
		if err != nil {
			return engine.WorktreeState{}, err
		}
		state := engine.WorktreeState{
			Clean:       changes.Empty(),
			HeadOID:     changes.HeadOID,
			HeadChanged: changes.HeadChanged,
			Dirty:       changes.Dirty,
		}
		if !state.Clean {
			switch {
			case changes.HeadChanged:
				state.Reason = "Claude action workspace HEAD changed during the attempt"
			case changes.Dirty:
				state.Reason = "Claude action workspace was modified during the attempt"
			default:
				state.Reason = "Claude action workspace was not left untouched"
			}
		}
		return state, nil
	}
	state, err := check(c.primary, expectedHeadOID)
	if err != nil || !state.Clean {
		return state, err
	}
	extraExpected := expectedHeadOID
	if strings.TrimSpace(c.extraHeadOID) != "" {
		extraExpected = c.extraHeadOID
	}
	extraState, err := check(c.extra, extraExpected)
	if err != nil {
		return engine.WorktreeState{}, err
	}
	if !extraState.Clean {
		return extraState, nil
	}
	return state, nil
}

func (r *Runner) newSnapshot(ctx context.Context, stateDir, workspaceDir, headSHA, baseSHA string) (*workspace.Snapshot, error) {
	tmpParent := filepath.Join(stateDir, "tmp")
	if err := os.MkdirAll(tmpParent, 0o700); err != nil {
		return nil, review.WrapError(review.ClassInternal, "ci.snapshot", err)
	}
	originURL, _ := r.gitOutput(ctx, workspaceDir, nil, "remote", "get-url", "origin")
	return workspace.NewSnapshot(ctx, workspace.SnapshotOptions{
		SourceDir:           workspaceDir,
		HeadOID:             headSHA,
		BaseOID:             baseSHA,
		OriginURL:           sanitizeOriginURL(originURL),
		TempParent:          tmpParent,
		ScrubOpenCodeConfig: true,
		GitPath:             r.opts.GitPath,
	})
}

func (r *Runner) prepareActionFixCheckout(ctx context.Context, stateDir, workspaceDir string, grant policy.FixGrant) (policy.FixGrant, error) {
	if !grant.AllowFix || !grant.Allowed() {
		return grant, nil
	}
	if err := ctx.Err(); err != nil {
		return grant, wrapContext("ci.prepare.fix", err)
	}
	env := isolatedGitEnv(r.opts.Environ)
	head, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(head, grant.HeadOID) {
		return grant.Downgrade(policy.DowngradeHeadChanged, policy.ReasonHeadMoved), nil
	}
	if _, err := r.gitOutput(ctx, workspaceDir, env, "checkout", "-B", grant.HeadRef, grant.HeadOID); err != nil {
		return grant.Downgrade(policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	checked, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "HEAD")
	if err != nil || !strings.EqualFold(checked, grant.HeadOID) {
		_, _ = r.gitOutput(ctx, workspaceDir, env, "checkout", "--detach", grant.HeadOID)
		return grant.Downgrade(policy.DowngradeHeadCheckoutFailed, policy.ReasonHeadCheckout), nil
	}
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "push.default", "current")
	if _, err := r.gitOutput(ctx, workspaceDir, env, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+grant.HeadRef); err == nil {
		_, _ = r.gitOutput(ctx, workspaceDir, env, "branch", "--set-upstream-to=origin/"+grant.HeadRef, grant.HeadRef)
	}
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "user.name", "github-actions[bot]")
	_, _ = r.gitOutput(ctx, workspaceDir, env, "config", "--local", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")
	downgrade := func(reason policy.DowngradeReason, message string) (policy.FixGrant, error) {
		_, _ = r.gitOutput(context.Background(), workspaceDir, env, "checkout", "--detach", grant.HeadOID)
		return grant.Downgrade(reason, message), nil
	}
	if _, err := os.Stat(filepath.Join(workspaceDir, "package-lock.json")); err == nil {
		runner := rt.Runner{DefaultTimeout: 10 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
		res, runErr := runner.Run(ctx, rt.Command{
			Path:    "npm",
			Args:    []string{"ci", "--ignore-scripts", "--no-audit", "--no-fund", "--prefer-offline"},
			Dir:     workspaceDir,
			Env:     env,
			Timeout: 10 * time.Minute,
		})
		if runErr != nil {
			_ = res
			return downgrade(policy.DowngradeDependencySetupFailed, policy.ReasonDependencyInstall)
		}
	}
	patchPath := filepath.Join(workspaceDir, "node_modules", ".bin", "patch-package")
	if info, err := os.Lstat(patchPath); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
		resolved, resolveErr := filepath.EvalSymlinks(patchPath)
		rootResolved, rootErr := filepath.EvalSymlinks(workspaceDir)
		if resolveErr != nil || rootErr != nil || !pathWithin(resolved, rootResolved) {
			return downgrade(policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage)
		}
		runner := rt.Runner{DefaultTimeout: 5 * time.Minute, MaxStdoutBytes: 1 << 20, MaxStderrBytes: 1 << 20}
		if _, runErr := runner.Run(ctx, rt.Command{Path: resolved, Dir: workspaceDir, Env: env, Timeout: 5 * time.Minute}); runErr != nil {
			return downgrade(policy.DowngradePatchVerificationFailed, policy.ReasonPatchPackage)
		}
	}
	_ = stateDir
	return grant, nil
}

func (r *Runner) restoreWorkspaceHooks(ctx context.Context, stateDir, workspaceDir string, hooks HooksState) error {
	if !hooks.Captured {
		return nil
	}
	env := isolatedGitEnv(r.opts.Environ)
	var restoreErr error
	if hooks.HadPrior && hooks.PriorPath != "" {
		if _, err := r.gitOutput(ctx, workspaceDir, env, "config", "--local", "core.hooksPath", hooks.PriorPath); err != nil {
			restoreErr = err
		}
	} else {
		_, err := r.gitOutput(ctx, workspaceDir, env, "config", "--local", "--unset", "core.hooksPath")
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 1 && exitErr.ExitCode() != 5) {
				restoreErr = err
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(stateDir, "empty-hooks")); err != nil && restoreErr == nil {
		restoreErr = err
	}
	return restoreErr
}

func (r *Runner) loadConfig(ctx context.Context, policyRoot, workspaceDir string, explicit provider.Settings) (provider.Config, error) {
	if err := ctx.Err(); err != nil {
		return provider.Config{}, err
	}
	if r.opts.Config != nil {
		cfg := *r.opts.Config
		if r.opts.Registry != nil {
			cfg.Registry = r.opts.Registry.Clone()
		} else if cfg.Registry != nil {
			cfg.Registry = cfg.Registry.Clone()
		}
		if cfg.Registry == nil {
			reg, err := provider.DefaultRegistry()
			if err != nil {
				return provider.Config{}, err
			}
			cfg.Registry = reg
		}
		if cfg.Registry == nil {
			return provider.Config{}, errors.New("config registry is nil")
		}
		return cfg, nil
	}
	cfg, err := provider.Load(provider.LoadOptions{
		ProjectRoot:        workspaceDir,
		TrustedRoot:        policyRoot,
		TrustProjectConfig: false,
		CI:                 true,
		ConfigDir:          filepath.Join(policyRoot, ".freshayes"),
		Explicit:           explicit,
	})
	if err != nil {
		return provider.Config{}, err
	}
	if r.opts.Registry != nil {
		cfg.Registry = r.opts.Registry.Clone()
	}
	return cfg, nil
}

func (r *Runner) githubClient() (*intake.Client, error) {
	baseURL := strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_GITHUB_API_URL"), r.env("GITHUB_API_URL")))
	token := strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_GITHUB_TOKEN"), r.env("GH_TOKEN"), r.env("GITHUB_TOKEN")))
	return intake.NewClient(intake.ClientOptions{
		BaseURL:    baseURL,
		Token:      token,
		HTTPClient: r.opts.HTTPClient,
	})
}

func (r *Runner) discovery() provider.Discovery {
	if r.opts.Discovery != nil {
		return r.opts.Discovery
	}
	return provider.NewOSDiscovery()
}

func (r *Runner) eventPayload(path string, data []byte) ([]byte, error) {
	if data != nil {
		if len(data) > MaxEventBytes {
			return nil, invalid("ci.event", "event payload exceeds size limit")
		}
		return append([]byte(nil), data...), nil
	}
	if strings.TrimSpace(path) == "" {
		path = r.env("GITHUB_EVENT_PATH")
	}
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, invalid("ci.event", "read event payload: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, invalid("ci.event", "event payload must be a regular file")
	}
	if info.Size() > MaxEventBytes {
		return nil, invalid("ci.event", "event payload exceeds size limit")
	}
	data, err = os.ReadFile(path)
	if err != nil {
		return nil, invalid("ci.event", "read event payload: %v", err)
	}
	if len(data) > MaxEventBytes {
		return nil, invalid("ci.event", "event payload exceeds size limit")
	}
	return data, nil
}

func (r *Runner) parseEvent(eventName, path string, data []byte) (intake.Event, error) {
	if eventName == "" {
		eventName = r.env("GITHUB_EVENT_NAME")
	}
	if eventName == "" {
		return intake.Event{}, invalid("ci.event", "event name is required")
	}
	payload, err := r.eventPayload(path, data)
	if err != nil {
		return intake.Event{}, err
	}
	event, err := intake.ParseWebhook(eventName, payload)
	if err != nil {
		return intake.Event{}, invalid("ci.event", "%v", err)
	}
	if event.Repository == "" {
		event.Repository = r.env("GITHUB_REPOSITORY")
	}
	return event, nil
}

func parseDispatchReviewers(eventName string, payload []byte) ([]string, error) {
	if eventName != intake.EventWorkflowDispatch || len(payload) == 0 {
		return nil, nil
	}
	var raw struct {
		Inputs map[string]json.RawMessage `json:"inputs"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("decode dispatch inputs: %w", err)
	}
	value, ok := raw.Inputs["reviewers"]
	if !ok {
		return nil, nil
	}
	var rawValue any
	if err := json.Unmarshal(value, &rawValue); err != nil {
		return nil, fmt.Errorf("invalid reviewers input")
	}
	var items []string
	switch typed := rawValue.(type) {
	case nil:
		return nil, nil
	case string:
		for _, part := range strings.FieldsFunc(typed, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				items = append(items, trimmed)
			}
		}
	case []any:
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("invalid reviewers input")
			}
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				items = append(items, trimmed)
			}
		}
	default:
		return nil, fmt.Errorf("invalid reviewers input")
	}
	if len(items) == 0 {
		return nil, nil
	}
	if _, err := publish.ParseReviewers(items); err != nil {
		return nil, fmt.Errorf("invalid reviewers input: %w", err)
	}
	return items, nil
}

func validateTrustedRoots(trustedRoot, policyRoot, workspaceDir, stateDir string) error {
	for name, dir := range map[string]string{
		"trusted-root": trustedRoot,
		"policy-root":  policyRoot,
		"workspace":    workspaceDir,
	} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return invalid("ci.paths", "%s must be an existing directory: %s", name, dir)
		}
	}
	for name, dir := range map[string]string{
		"trusted-root": trustedRoot,
		"policy-root":  policyRoot,
		"state-dir":    stateDir,
	} {
		if pathWithin(dir, workspaceDir) || samePath(dir, workspaceDir) {
			return invalid("ci.paths", "%s must be outside the review workspace", name)
		}
	}
	return nil
}

func validateTrustedComposite(trustedRoot string) error {
	rootResolved, err := filepath.EvalSymlinks(trustedRoot)
	if err != nil {
		return invalid("ci.paths", "trusted root cannot be resolved: %v", err)
	}
	actionPath := filepath.Join(trustedRoot, "actions", "claude", "action.yml")
	info, err := os.Lstat(actionPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return invalid("ci.paths", "trusted Claude composite action is missing from trusted root")
	}
	resolved, err := filepath.EvalSymlinks(actionPath)
	if err != nil || !pathWithin(resolved, rootResolved) {
		return invalid("ci.paths", "trusted Claude composite action escapes the trusted root")
	}
	return nil
}

func neutralizeWorkspaceConfig(ctx context.Context, r *Runner, workspaceDir string) error {
	env := isolatedGitEnv(r.opts.Environ)
	// Mark tracked config paths assume-unchanged before removing them so a
	// later fix commit cannot stage the removals.
	paths := []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json", "opencode.json", "opencode.jsonc", ".opencode"}
	args := append([]string{"ls-files", "-z", "--"}, paths...)
	listed, err := r.gitOutput(ctx, workspaceDir, env, args...)
	if err == nil {
		for _, token := range strings.Split(listed, "\x00") {
			if token == "" || token == ".opencode/skills" || strings.HasPrefix(token, ".opencode/skills/") {
				continue
			}
			_, _ = r.gitOutput(ctx, workspaceDir, env, "update-index", "--assume-unchanged", "--", token)
		}
	}
	for _, rel := range []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json", "opencode.json", "opencode.jsonc"} {
		target := filepath.Join(workspaceDir, filepath.FromSlash(rel))
		if info, err := os.Lstat(target); err == nil {
			if info.IsDir() {
				if err := os.RemoveAll(target); err != nil {
					return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
				}
			} else if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
		}
	}
	opencodeDir := filepath.Join(workspaceDir, ".opencode")
	if info, err := os.Lstat(opencodeDir); err == nil {
		if !info.IsDir() {
			if err := os.Remove(opencodeDir); err != nil {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
		} else {
			entries, err := os.ReadDir(opencodeDir)
			if err != nil {
				return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
			}
			for _, entry := range entries {
				if entry.Name() == "skills" {
					continue
				}
				if err := os.RemoveAll(filepath.Join(opencodeDir, entry.Name())); err != nil {
					return review.WrapError(review.ClassInternal, "ci.prepare.config", err)
				}
			}
		}
	}
	return nil
}

func (r *Runner) backendEnvSecrets() []string {
	// Secret values are read only to redact diagnostics and to verify state.
	names := []string{"GITHUB_TOKEN", "GH_TOKEN", "FRESHAYES_GITHUB_TOKEN"}
	reg := r.opts.Registry
	if reg == nil && r.opts.Config != nil {
		reg = r.opts.Config.Registry
	}
	if reg == nil {
		if defaultReg, err := provider.DefaultRegistry(); err == nil {
			reg = defaultReg
		}
	}
	if reg != nil {
		for _, p := range reg.Providers {
			names = append(names, p.AuthEnvVars...)
			names = append(names, p.CandidateEnvVars...)
			if p.ProbeEnvVar != "" {
				names = append(names, p.ProbeEnvVar)
			}
		}
	}
	names = append(names, "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_API_KEY", "COMMANDCODE_API_KEY", "DEEPSEEK_API_KEY", "OPENCODE_API_KEY", "OPENROUTER_API_KEY")
	return names
}

func (r *Runner) secretValues() []string {
	seen := make(map[string]bool)
	var values []string
	for _, name := range r.backendEnvSecrets() {
		if seen[name] {
			continue
		}
		seen[name] = true
		if value := r.env(name); len(value) >= 4 {
			values = append(values, value)
		}
	}
	return values
}

func (r *Runner) newObserver() review.Observer {
	redactor := rt.NewRedactor(r.secretValues()...)
	return review.ObserverFunc(func(progress review.Progress) {
		line := strings.TrimSpace(progress.Stage)
		if msg := strings.TrimSpace(progress.Message); msg != "" {
			if line == "" {
				line = msg
			} else {
				line += ": " + msg
			}
		}
		if line == "" {
			return
		}
		line = redactor.Redact(line)
		line = strings.ReplaceAll(line, "\n", " ")
		line = strings.ReplaceAll(line, "\r", " ")
		if len(line) > 512 {
			line = line[:509] + "..."
		}
		fmt.Fprintf(r.opts.Stderr, "freshayes ci: %s\n", line)
	})
}

func (r *Runner) workflowRunURL(repo, runID string) string {
	runID = strings.TrimSpace(runID)
	if runID == "" || !runIDTokenRE.MatchString(runID) {
		return ""
	}
	if _, err := intake.RepositoryPath(repo); err != nil {
		return ""
	}
	server := strings.TrimSpace(r.env("GITHUB_SERVER_URL"))
	if server == "" || !strings.HasPrefix(server, "https://") || strings.ContainsAny(server, "\r\n") {
		return ""
	}
	return strings.TrimRight(server, "/") + "/" + repo + "/actions/runs/" + runID
}

func (r *Runner) env(name string) string {
	value := ""
	for _, entry := range r.opts.Environ {
		key, val, ok := strings.Cut(entry, "=")
		if ok && key == name {
			value = val
		}
	}
	return value
}

func (r *Runner) envBool(names ...string) bool {
	for _, name := range names {
		raw, ok := r.lookupEnv(name)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "yes", "on":
			return true
		default:
			return false
		}
	}
	return false
}

func (r *Runner) lookupEnv(name string) (string, bool) {
	for i := len(r.opts.Environ) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(r.opts.Environ[i], "=")
		if ok && key == name {
			return value, true
		}
	}
	return "", false
}

func (r *Runner) intEnv(name string, fallback int) int {
	raw := strings.TrimSpace(r.env(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func (r *Runner) envSettings(base provider.Settings) (provider.Settings, error) {
	if len(base.ModelOptions) == 0 {
		raw := firstNonEmpty(r.env("FRESHAYES_MODEL_OPTIONS"), r.env("PR_REVIEW_MODEL_OPTIONS"))
		if strings.TrimSpace(raw) != "" {
			options, err := provider.ParseModelOptions(raw)
			if err != nil {
				return provider.Settings{}, err
			}
			base.ModelOptions = options
		}
	}
	if strings.TrimSpace(base.Provider) == "" && strings.TrimSpace(base.Model) == "" {
		base.Provider = strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_PROVIDER"), r.env("PR_REVIEW_PROVIDER")))
		base.Model = strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_MODEL"), r.env("PR_REVIEW_MODEL")))
	}
	if strings.TrimSpace(base.Effort) == "" {
		base.Effort = strings.TrimSpace(r.env("FRESHAYES_EFFORT"))
	}
	return base, nil
}

func (r *Runner) verifyPushedFixHead(ctx context.Context, workspaceDir, baseSHA, newSHA string) error {
	if err := validateCommitSHA(newSHA); err != nil {
		return fmt.Errorf("invalid pushed PR head: %v", err)
	}
	head, err := r.gitOutput(ctx, workspaceDir, nil, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("read workspace HEAD: %v", err)
	}
	if !strings.EqualFold(head, newSHA) {
		return fmt.Errorf("workspace HEAD %s does not match PR head %s", head, newSHA)
	}
	if _, err := r.gitOutput(ctx, workspaceDir, nil, "merge-base", "--is-ancestor", baseSHA, newSHA); err != nil {
		return fmt.Errorf("PR head %s is not descended from prepared head %s", newSHA, baseSHA)
	}
	return nil
}

func (r *Runner) nowString() string {
	return r.opts.Now().UTC().Format(time.RFC3339)
}

func (r *Runner) gitOutput(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	gitPath := strings.TrimSpace(r.opts.GitPath)
	if gitPath == "" {
		gitPath = "git"
	}
	full := append([]string{"--no-optional-locks", "--no-pager", "-C", dir}, args...)
	cmd := exec.CommandContext(ctx, gitPath, full...)
	if env == nil {
		env = isolatedGitEnv(r.opts.Environ)
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func isolatedGitEnv(source []string) []string {
	env := rt.BaseEnvironment(source)
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_PAGER=cat",
		"LC_ALL=C",
	)
	return env
}

func actionCompletion(req RunRequest) (engine.ActionCompletion, error) {
	outcome := strings.ToLower(strings.TrimSpace(req.ActionOutcome))
	if outcome == "" {
		outcome = "success"
	}
	completion := engine.ActionCompletion{ExecutionFile: strings.TrimSpace(req.ExecutionFile), ExitCode: req.ActionExitCode}
	switch outcome {
	case "success":
		completion.ExitCode = 0
	case "failure", "failed":
		if completion.ExitCode == 0 {
			completion.ExitCode = 1
		}
	case "timeout", "timed_out":
		completion.TimedOut = true
		completion.ExitCode = 124
	case "canceled", "cancelled":
		completion.Canceled = true
		completion.ExitCode = 130
	case "skipped":
		return completion, invalid("ci.resume", "skipped Claude action outcome cannot be resumed")
	default:
		return completion, invalid("ci.resume", "unsupported action outcome %q", req.ActionOutcome)
	}
	return completion, nil
}

func validateRunPaths(stateDir string, state *PhaseState, trustedRoot, policyRoot, workspaceDir string) error {
	for label, pair := range map[string]struct {
		given  string
		stored string
	}{
		"trusted-root": {trustedRoot, state.TrustedRoot},
		"policy-root":  {policyRoot, state.PolicyRoot},
		"workspace":    {workspaceDir, state.Workspace},
	} {
		if strings.TrimSpace(pair.given) == "" {
			continue
		}
		clean, err := cleanAbsPath(pair.given, label)
		if err != nil {
			return err
		}
		if clean != pair.stored {
			return invalid("ci.paths", "%s does not match prepared phase state", label)
		}
	}
	if state.Workspace != "" && (pathWithin(stateDir, state.Workspace) || samePath(stateDir, state.Workspace)) {
		return invalid("ci.paths", "state-dir must be outside the review workspace")
	}
	return nil
}

func defaultReviewInstructions(prNumber int) string {
	return fmt.Sprintf("Review pull request #%d for correctness, security vulnerabilities, regressions, and maintainability. Focus on the changed lines and their direct impact, report only actionable findings with exact locations, and end with the required review verdict line.", prNumber)
}

func sha256Hex(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum)
}

func cleanAbsPath(value, name string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", invalid("ci.paths", "%s is required", name)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", invalid("ci.paths", "%s contains NUL", name)
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", invalid("ci.paths", "%s: %v", name, err)
	}
	return filepath.Clean(abs), nil
}

func pathWithin(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, erra := os.Stat(a)
	ib, errb := os.Stat(b)
	return erra == nil && errb == nil && os.SameFile(ia, ib)
}

func sanitizeOriginURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		// Reject URLs carrying userinfo so credentials never enter snapshot config.
		if at := strings.Index(trimmed, "@"); at >= 0 {
			scheme := strings.Index(trimmed, "://")
			hostStart := scheme + 3
			if at > hostStart && !strings.Contains(trimmed[hostStart:at], "/") {
				trimmed = trimmed[:hostStart] + trimmed[at+1:]
			}
		}
	}
	return trimmed
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func firstError(err error, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

func safeMessage(err error, secrets []string) string {
	if err == nil {
		return ""
	}
	message := rt.NewRedactor(secrets...).Redact(err.Error())
	message = strings.ReplaceAll(message, "\r", " ")
	message = strings.ReplaceAll(message, "\n", " ")
	if len(message) > 512 {
		message = message[:509] + "..."
	}
	return strings.TrimSpace(message)
}

func invalid(op, format string, args ...any) error {
	return review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf(format, args...))
}

func wrapClass(err error, class review.ErrorClass, op string) error {
	if err == nil {
		return nil
	}
	if review.ErrorClassOf(err) != review.ClassInternal {
		return err
	}
	return review.WrapError(class, op, err)
}

func wrapContext(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}

func (r *Runner) eventIdentity() (string, int) {
	repo := strings.TrimSpace(r.env("GITHUB_REPOSITORY"))
	prNumber, _ := strconv.Atoi(strings.TrimSpace(r.env("FRESHAYES_CI_PR_NUMBER")))
	eventName := r.env("GITHUB_EVENT_NAME")
	if eventName != "" {
		if event, err := r.parseEvent(eventName, "", nil); err == nil {
			if event.Repository != "" {
				repo = event.Repository
			}
			if event.Number() > 0 {
				prNumber = event.Number()
			}
		}
	}
	if _, err := intake.RepositoryPath(repo); err != nil {
		return "", 0
	}
	return repo, prNumber
}
