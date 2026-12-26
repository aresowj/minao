package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/aresowj/freshayes/internal/output"
	"github.com/aresowj/freshayes/internal/policy"
	"github.com/aresowj/freshayes/internal/prompt"
	"github.com/aresowj/freshayes/internal/provider"
	"github.com/aresowj/freshayes/internal/review"
	rt "github.com/aresowj/freshayes/internal/runtime"
)

const (
	// ExitSuccess is returned for a completed review or an empty dry-run.
	ExitSuccess = 0
	// ExitFailure is returned for runtime, incomplete, or publication failures.
	ExitFailure = 1
	// ExitUsage is returned for invalid requests and unsupported selections.
	ExitUsage = 2
	// ExitHandoff signals a single attempt that left a workflow failover open.
	ExitHandoff = 75
	// ExitTimeout is returned when the final attempt exhausted its timeout.
	ExitTimeout = 124
	// ExitCanceled is returned for terminal context cancellation.
	ExitCanceled = 130
)

// ErrHandoff marks an eligible failure with a next candidate still available
// when OfferHandoff is requested.
var ErrHandoff = errors.New("engine: review failed over to next provider")

// Parser turns a backend's final Markdown response into an execution result.
type Parser interface {
	Parse(response string, opts output.ParseOptions) (review.ExecutionResult, error)
}

// ParserFunc adapts a function to Parser.
type ParserFunc func(response string, opts output.ParseOptions) (review.ExecutionResult, error)

// Parse calls f when non-nil.
func (f ParserFunc) Parse(response string, opts output.ParseOptions) (review.ExecutionResult, error) {
	if f == nil {
		return output.ParseResponse(response, opts)
	}
	return f(response, opts)
}

// PromptComposer composes trusted and untrusted layers into one prompt.
type PromptComposer func(input prompt.Input) (string, error)

// PromptOptions configures the trusted layers supplied to the prompt composer.
type PromptOptions struct {
	ProjectInstructions string
	Focus               string
	InstructionsFile    *prompt.InstructionsFile
	BackendGuidance     string
}

// PreparedAction is opaque prepared state owned by an Action-backed backend.
type PreparedAction interface {
	Close() error
}

// ActionPreparer prepares an isolated backend invocation whose execution is
// completed outside the engine, such as the Claude Code Action.
type ActionPreparer interface {
	PrepareAction(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error)
}

// ActionResumer finalizes evidence from an Action-backed execution.
type ActionResumer interface {
	ResumeAction(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error)
}

// ActionBridge adapts a backend's prepare/finalize pair for Action-backed runs.
type ActionBridge struct {
	Prepare func(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error)
	Resume  func(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error)
}

// PrepareAction invokes the configured prepare hook.
func (b *ActionBridge) PrepareAction(ctx context.Context, request review.ExecutionRequest) (PreparedAction, error) {
	if b == nil || b.Prepare == nil {
		return nil, review.WrapError(review.ClassUnsupported, "engine.action", errors.New("action prepare is not configured"))
	}
	return b.Prepare(ctx, request)
}

// ResumeAction invokes the configured resume hook.
func (b *ActionBridge) ResumeAction(ctx context.Context, request review.ExecutionRequest, prepared PreparedAction, completion ActionCompletion) (review.ExecutionResult, error) {
	if b == nil || b.Resume == nil {
		return review.ExecutionResult{}, review.WrapError(review.ClassUnsupported, "engine.action", errors.New("action resume is not configured"))
	}
	return b.Resume(ctx, request, prepared, completion)
}

// ActionCompletion carries evidence from an external Action execution.
type ActionCompletion struct {
	ExecutionFile   string
	Stdout          []byte
	Stderr          []byte
	ExitCode        int
	StdoutTruncated bool
	TimedOut        bool
	Canceled        bool
}

// Options configures an Engine. All external effects are injected ports.
type Options struct {
	Registry           *provider.Registry
	Discovery          provider.Discovery
	Source             review.InputSource
	Backends           map[string]review.Backend
	BackendFor         func(provider.ResolvedProvider) (review.Backend, error)
	Parser             Parser
	ComposePrompt      PromptComposer
	Prompt             PromptOptions
	Worktree           WorktreeChecker
	Clock              Clock
	Publisher          review.Publisher
	Observer           review.Observer
	Diagnostics        io.Writer
	ModelCapabilities  ModelCapabilityResolver
	FailoverClassifier FailoverClassifier
	Action             *ActionBridge
	Run                RunOptions
}

// RunOptions configures one review run.
type RunOptions struct {
	ExplicitProvider string
	ExplicitModel    string
	RepoProvider     string
	RepoModel        string
	Excludes         []string
	Check            provider.CheckOptions
	MaxAttempts      int
	StepBudget       time.Duration
	TimeoutOverride  time.Duration
	DryRun           bool
	OfferHandoff     bool
	AutoFix          bool
	FixAuthorized    bool
	FixGrant         policy.FixGrant
	AuthorizePublish bool
	ActionCompletion *ActionCompletion
}

// Engine composes injected ports into one review pipeline.
type Engine struct {
	registry          *provider.Registry
	discovery         provider.Discovery
	parser            Parser
	compose           PromptComposer
	worktree          WorktreeChecker
	clock             Clock
	modelCapabilities ModelCapabilityResolver
	failover          FailoverClassifier
	opts              Options
}

// New validates and constructs an Engine without performing I/O.
func New(opts Options) (*Engine, error) {
	const op = "engine.New"
	if opts.Registry == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("registry is required"))
	}
	reg := opts.Registry.Clone()
	if reg == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("registry is required"))
	}
	if err := reg.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	opts.Registry = reg
	if opts.Discovery == nil {
		opts.Discovery = provider.NewOSDiscovery()
	}
	if opts.Parser == nil {
		opts.Parser = ParserFunc(output.ParseResponse)
	}
	if opts.ComposePrompt == nil {
		opts.ComposePrompt = prompt.Compose
	}
	if opts.Clock == nil {
		opts.Clock = SystemClock{}
	}
	if opts.Worktree == nil {
		opts.Worktree = defaultWorktreeChecker{}
	}
	if opts.Backends != nil {
		copied := make(map[string]review.Backend, len(opts.Backends))
		for name, backend := range opts.Backends {
			copied[name] = backend
		}
		opts.Backends = copied
	}
	if opts.Run.MaxAttempts < 0 || opts.Run.StepBudget < 0 || opts.Run.TimeoutOverride < 0 {
		return nil, review.WrapError(review.ClassInvalidRequest, op, errors.New("run limits must not be negative"))
	}
	return &Engine{
		registry:          reg,
		discovery:         opts.Discovery,
		parser:            opts.Parser,
		compose:           opts.ComposePrompt,
		worktree:          opts.Worktree,
		clock:             opts.Clock,
		modelCapabilities: opts.ModelCapabilities,
		failover:          opts.FailoverClassifier,
		opts:              opts,
	}, nil
}

// DefaultRunOptions returns a copy of the options used by RequestReview.
func (e *Engine) DefaultRunOptions() RunOptions {
	if e == nil {
		return RunOptions{}
	}
	return cloneRunOptions(e.opts.Run)
}

// Defaults exposes a copy of the engine configuration for composition roots.
func (e *Engine) Defaults() Options {
	if e == nil {
		return Options{}
	}
	copied := e.opts
	copied.Registry = e.registry
	if e.opts.Backends != nil {
		copied.Backends = make(map[string]review.Backend, len(e.opts.Backends))
		for name, backend := range e.opts.Backends {
			copied.Backends[name] = backend
		}
	}
	return copied
}

func (e *Engine) backendFor(rp provider.ResolvedProvider) (review.Backend, error) {
	if e.opts.BackendFor != nil {
		backend, err := e.opts.BackendFor(rp)
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, fmt.Errorf("backend resolver returned nil for provider %q", rp.Name)
		}
		return backend, nil
	}
	if e.opts.Backends != nil {
		if backend := e.opts.Backends[rp.Name]; backend != nil {
			return backend, nil
		}
		if backend := e.opts.Backends[rp.HarnessName]; backend != nil {
			return backend, nil
		}
	}
	return nil, fmt.Errorf("no backend configured for provider %q (harness %q)", rp.Name, rp.HarnessName)
}

// RequestReview implements review.ReviewerRequester using the engine's
// configured default run options.
func (e *Engine) RequestReview(ctx context.Context, request review.ReviewRequest, observer review.Observer) (review.ReviewResult, error) {
	if e == nil {
		return review.ReviewResult{Status: review.StatusFailed}, review.WrapError(review.ClassInternal, "engine.RequestReview", errors.New("engine is nil"))
	}
	outcome, err := e.Run(ctx, request, e.DefaultRunOptions(), observer)
	return outcome.Result, err
}

// Preview is the safe, content-free description of a dry run.
type Preview struct {
	Provider          string              `json:"provider"`
	Harness           string              `json:"harness"`
	Model             string              `json:"model"`
	Effort            string              `json:"effort,omitempty"`
	Source            string              `json:"source"`
	Backend           string              `json:"backend"`
	TimeoutSeconds    int                 `json:"timeout_seconds"`
	AutoFix           bool                `json:"auto_fix"`
	DryRun            bool                `json:"dry_run"`
	PromptFile        string              `json:"prompt_file,omitempty"`
	PromptBytes       int                 `json:"prompt_bytes"`
	PromptSHA256      string              `json:"prompt_sha256"`
	InstructionsBytes int                 `json:"instructions_bytes"`
	Excluded          []string            `json:"excluded,omitempty"`
	Input             InputPreview        `json:"input"`
	Capabilities      review.Capabilities `json:"capabilities"`
	Limitations       []string            `json:"limitations,omitempty"`
}

// InputPreview describes collected material without its content or image bytes.
type InputPreview struct {
	Text           []TextPreview       `json:"text,omitempty"`
	Attachments    []AttachmentPreview `json:"attachments,omitempty"`
	Git            *review.GitScope    `json:"git,omitempty"`
	Limitations    []string            `json:"limitations,omitempty"`
	WorkspaceGiven bool                `json:"workspace_given"`
}

// TextPreview describes one labeled material block.
type TextPreview struct {
	Label string `json:"label"`
	Bytes int    `json:"bytes"`
}

// AttachmentPreview describes one attachment without its path or bytes.
type AttachmentPreview struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

// RunOutcome is the complete result of Run.
type RunOutcome struct {
	Result    review.ReviewResult `json:"result"`
	Preview   *Preview            `json:"preview,omitempty"`
	Handoff   bool                `json:"handoff,omitempty"`
	Published bool                `json:"published,omitempty"`
	ExitCode  int                 `json:"exit_code"`
}

// Run executes one review pipeline end to end.
func (e *Engine) Run(ctx context.Context, request review.ReviewRequest, opts RunOptions, observer review.Observer) (RunOutcome, error) {
	if e == nil {
		err := review.WrapError(review.ClassInternal, "engine.Run", errors.New("engine is nil"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts = cloneRunOptions(opts)
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = DefaultMaxAttempts
	}
	if opts.MaxAttempts < 0 || opts.StepBudget < 0 || opts.TimeoutOverride < 0 {
		err := review.WrapError(review.ClassInvalidRequest, "engine.Run", errors.New("run limits must not be negative"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if opts.TimeoutOverride > 0 && opts.TimeoutOverride < time.Second {
		err := review.WrapError(review.ClassInvalidRequest, "engine.Run", errors.New("timeout override must be at least one second"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if err := request.Validate(); err != nil {
		wrapped := review.WrapError(review.ClassInvalidRequest, "engine.Run", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	if opts.AutoFix && !opts.FixAuthorized {
		err := review.WrapError(review.ClassInvalidRequest, "engine.fix", errors.New("auto-fix requires explicit authorization"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if opts.ActionCompletion != nil && e.opts.Action == nil {
		err := review.WrapError(review.ClassInvalidRequest, "engine.action", errors.New("action completion supplied without an action bridge"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if e.opts.Source == nil {
		err := review.WrapError(review.ClassInternal, "engine.Run", errors.New("input source is not configured"))
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	notify := func(stage, message string, attempt int, route *RoutePlan) {
		progress := review.Progress{Stage: stage, Message: message, Attempt: attempt}
		if route != nil {
			progress.Backend = route.BackendID
			progress.Model = route.Model.String()
		}
		review.NotifyObserver(observer, progress)
	}

	if err := ctx.Err(); err != nil {
		wrapped := wrapContextError("engine.Run", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	notify("collect", "collecting review material", 0, nil)
	material, err := e.opts.Source.Collect(ctx, request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = wrapContextError("engine.collect", ctxErr)
		} else if review.ErrorClassOf(err) == review.ClassInternal {
			err = review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		}
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(err)}, err
	}
	if err := material.Validate(); err != nil {
		wrapped := review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		return RunOutcome{Result: failedReviewResult(nil, nil), ExitCode: ExitCodeFor(wrapped)}, wrapped
	}
	material = cloneReviewContext(material)

	composed, err := e.composePrompt(request, material)
	if err != nil {
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	instructions := TrustedInstructions(composed)
	if strings.TrimSpace(instructions) == "" {
		err := review.WrapError(review.ClassInvalidRequest, "engine.prompt", errors.New("composed prompt has no trusted instructions"))
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	notify("compose", "composed trusted instructions and delimited review material", 0, nil)

	requiredMedia := requiredMediaTypes(material)
	estimatedBytes := estimateInputBytes(instructions, material)
	routeInput := RouteInput{
		ExplicitProvider:    opts.ExplicitProvider,
		ExplicitModel:       opts.ExplicitModel,
		RepoProvider:        opts.RepoProvider,
		RepoModel:           opts.RepoModel,
		Excludes:            append([]string(nil), opts.Excludes...),
		Check:               opts.Check,
		RequireAuth:         !opts.DryRun,
		AllowWrite:          opts.AutoFix && opts.FixAuthorized,
		RequiredMedia:       requiredMedia,
		EstimatedInputBytes: estimatedBytes,
	}
	route, err := e.PlanRoute(ctx, routeInput)
	if err != nil {
		return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
	}
	if opts.AutoFix {
		if err := validateAutoFixTarget(material, route, opts); err != nil {
			return RunOutcome{Result: failedReviewResult(nil, &material), ExitCode: ExitCodeFor(err)}, err
		}
	}
	notify("route", "selected review provider and model", 0, &route)

	if opts.DryRun {
		preview := buildPreview(route, composed, instructions, material, opts)
		result := review.ReviewResult{Status: review.StatusSkipped}
		notify("dry_run", "preview only; no model call or publication performed", 0, &route)
		return RunOutcome{Result: result, Preview: &preview, ExitCode: ExitSuccess}, nil
	}

	baseTimeout := route.TimeoutSeconds
	if opts.TimeoutOverride > 0 {
		if override := int(opts.TimeoutOverride / time.Second); override > 0 && override < baseTimeout {
			baseTimeout = override
		}
	}
	route.TimeoutSeconds = baseTimeout

	maxAttempts := opts.MaxAttempts
	seen := make(map[string]bool)
	excludeList := normalizeExcludes(opts.Excludes)
	attempts := make([]review.Attempt, 0, maxAttempts)
	var chainStart time.Time
	if opts.StepBudget > 0 {
		chainStart = e.clock.Now()
	}
	current := route

	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			wrapped := wrapContextError("engine.Run", err)
			final := failedReviewResult(attempts, &material)
			notify("complete", "review canceled", attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		key := routeKey(current.Selection.Provider, current.Selection.Model)
		if seen[key] {
			err := review.WrapError(review.ClassInternal, "engine.route", fmt.Errorf("candidate %s repeated", key))
			final := failedReviewResult(attempts, &material)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
		}
		seen[key] = true
		excludeList = appendUniqueString(excludeList, key)

		hasNext := false
		var nextRoute RoutePlan
		if attempt < maxAttempts {
			nextInput := routeInput
			nextInput.ExplicitProvider = ""
			nextInput.ExplicitModel = ""
			nextInput.RepoProvider = ""
			nextInput.RepoModel = ""
			nextInput.Excludes = append([]string(nil), excludeList...)
			if candidate, nextErr := e.NextRoute(ctx, nextInput); nextErr == nil {
				nextKey := routeKey(candidate.Selection.Provider, candidate.Selection.Model)
				if !seen[nextKey] {
					nextRoute = candidate
					hasNext = true
				}
			} else if ctx.Err() != nil {
				wrapped := wrapContextError("engine.route", ctx.Err())
				final := failedReviewResult(attempts, &material)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
		}

		timeout := baseTimeout
		if opts.StepBudget > 0 {
			remaining := opts.StepBudget - StepBudgetReserve - e.clock.Now().Sub(chainStart)
			if remaining < MinimumAttemptBudget {
				if attempt == 1 {
					err := review.WrapError(review.ClassUnavailable, "engine.budget",
						fmt.Errorf("the %ds step budget leaves no room for a review attempt", durationSeconds(opts.StepBudget)))
					final := failedReviewResult(attempts, &material)
					notify("complete", "step budget too small for an attempt", attempt, &current)
					return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
				}
				notify("budget", fmt.Sprintf("only %ds of the %ds step budget remains; this is the last attempt",
					durationSecondsClamped(remaining), durationSeconds(opts.StepBudget)), attempt, &current)
				remaining = MinimumAttemptBudget
				hasNext = false
			}
			if narrowed := durationSeconds(remaining); narrowed > 0 && narrowed < timeout {
				timeout = narrowed
				notify("route", fmt.Sprintf("narrowing '%s' to %ds to stay inside the %ds step budget",
					key, timeout, durationSeconds(opts.StepBudget)), attempt, &current)
			}
		}
		if attempt >= maxAttempts {
			hasNext = false
		}

		requestID := request.ID
		execRequest := review.ExecutionRequest{
			RequestID:      requestID,
			Model:          current.Model,
			Instructions:   instructions,
			Context:        cloneReviewContext(material),
			TimeoutSeconds: timeout,
		}
		if err := execRequest.Validate(); err != nil {
			wrapped := review.WrapError(review.ClassInvalidRequest, "engine.attempt", err)
			final := failedReviewResult(attempts, &material)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}

		notify("attempt", "starting review attempt", attempt, &current)
		attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
		started := e.clock.Now()
		// Action completion evidence belongs to the initial prepared Action
		// invocation. A later failover attempt must execute its own backend
		// rather than replaying stale completion evidence.
		useAction := attempt == 1 && e.opts.Action != nil && opts.ActionCompletion != nil
		var (
			result   review.ExecutionResult
			execErr  error
			prepared PreparedAction
		)
		if useAction {
			prepared, execErr = e.opts.Action.PrepareAction(attemptCtx, execRequest)
			if execErr == nil && prepared == nil {
				execErr = review.WrapError(review.ClassInternal, "engine.action", errors.New("action prepare returned nil preparation"))
			}
			if execErr == nil {
				result, execErr = e.opts.Action.ResumeAction(attemptCtx, execRequest, prepared, *opts.ActionCompletion)
			}
			if prepared != nil {
				_ = prepared.Close()
			}
		} else {
			result, execErr = current.Backend.Execute(attemptCtx, execRequest, observer)
		}
		parentErr := ctx.Err()
		parentCanceled := parentErr != nil
		attemptTimedOut := !parentCanceled && attemptCtx.Err() == context.DeadlineExceeded
		cancel()
		durationMS := durationMilliseconds(e.clock.Now().Sub(started))

		if parentCanceled {
			reason := "review canceled"
			var wrapped error
			if errors.Is(parentErr, context.DeadlineExceeded) {
				reason = "review deadline exceeded"
				wrapped = review.WrapError(review.ClassTimeout, "engine.Run", parentErr)
			} else {
				wrapped = review.WrapError(review.ClassCanceled, "engine.Run", context.Canceled)
			}
			attempts = append(attempts, review.Attempt{
				Backend: current.BackendID, Model: current.Model,
				Status: review.StatusFailed, Reason: reason, DurationMilliseconds: durationMS,
			})
			final := failedReviewResult(attempts, &material)
			notify("complete", reason, attempt, &current)
			return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
		}
		if attemptTimedOut {
			if execErr == nil || !isTimeoutError(execErr) {
				execErr = review.WrapError(review.ClassTimeout, "engine.attempt",
					fmt.Errorf("attempt hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
			}
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: fmt.Sprintf("attempt timed out after %ds", timeout)}
		}
		if execErr == nil && result.Status == "" {
			execErr = review.WrapError(review.ClassIncomplete, "engine.attempt", errors.New("backend returned no execution result"))
		}
		if execErr == nil && result.Status == review.StatusSkipped {
			execErr = review.WrapError(review.ClassIncomplete, "engine.attempt", errors.New("backend skipped the review"))
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: "backend skipped the review"}
		}

		var parsed review.ExecutionResult
		if execErr == nil && result.Status == review.StatusCompleted {
			parsed, execErr = e.parseResponse(result)
			if execErr != nil {
				result = review.ExecutionResult{Status: review.StatusFailed, Reason: failureReason(execErr, review.ExecutionResult{})}
			}
		}
		if execErr == nil && result.Status == review.StatusCompleted && parsed.Status == review.StatusCompleted {
			attempts = append(attempts, review.Attempt{
				Backend: current.BackendID, Model: current.Model,
				Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
			})
			final, finishErr := e.completeResult(parsed, attempts, material)
			if finishErr != nil {
				final = failedReviewResult(attempts, &material)
				notify("complete", "review result was incomplete", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(finishErr)}, finishErr
			}
			notify("complete", "review completed", attempt, &current)
			outcome := RunOutcome{Result: final, ExitCode: ExitSuccess}
			if err := e.maybePublish(ctx, request, final, opts, observer); err != nil {
				outcome.ExitCode = ExitCodeFor(err)
				return outcome, err
			}
			if opts.AuthorizePublish && e.opts.Publisher != nil {
				outcome.Published = true
			}
			return outcome, nil
		}

		failure := result
		if failure.Status == review.StatusCompleted {
			failure.Status = review.StatusFailed
		}
		if failure.Reason == "" {
			failure.Reason = failureReason(execErr, failure)
		}
		attempts = append(attempts, review.Attempt{
			Backend: current.BackendID, Model: current.Model,
			Status: review.StatusFailed, Reason: safeText(failure.Reason), DurationMilliseconds: durationMS,
		})
		notify("attempt", "attempt failed: "+safeText(failure.Reason), attempt, &current)

		eligible := e.failoverEligible(failure, execErr)
		blockReason := ""
		if eligible && hasNext {
			if ctx.Err() != nil {
				wrapped := wrapContextError("engine.Run", ctx.Err())
				final := failedReviewResult(attempts, &material)
				notify("complete", "review canceled", attempt, &current)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
			expectedHead := ""
			if material.Git != nil {
				expectedHead = material.Git.HeadSHA
			}
			if opts.AutoFix {
				expectedHead = opts.FixGrant.HeadOID
			}
			untouched, reason, checkErr := e.checkUntouched(ctx, material.Workspace, expectedHead)
			if ctx.Err() != nil {
				wrapped := wrapContextError("engine.Run", ctx.Err())
				final := failedReviewResult(attempts, &material)
				return RunOutcome{Result: final, ExitCode: ExitCodeFor(wrapped)}, wrapped
			}
			if !untouched {
				blockReason = reason
				if blockReason == "" && checkErr != nil {
					blockReason = safeText(checkErr.Error())
				}
				if blockReason == "" {
					blockReason = "review checkout was modified; refusing failover"
				}
				eligible = false
			}
		}

		if eligible && hasNext {
			if opts.OfferHandoff {
				final := failedReviewResult(attempts, &material)
				handoffErr := review.WrapError(review.ClassUnavailable, "engine.failover",
					fmt.Errorf("%w: %s did not finish; next candidate is available", ErrHandoff, key))
				notify("failover", "eligible failure with another candidate available", attempt, &current)
				return RunOutcome{Result: final, Handoff: true, ExitCode: ExitHandoff}, handoffErr
			}
			notify("failover", fmt.Sprintf("'%s' did not finish (quota, rate-limit, auth error, or timeout); handing off", key), attempt, &current)
			current = nextRoute
			continue
		}

		final := failedReviewResult(attempts, &material)
		errOut := execErr
		if errOut == nil {
			if isTimeoutFailure(failure, nil) {
				errOut = review.WrapError(review.ClassTimeout, "engine.attempt", fmt.Errorf("%s: %w", safeText(failure.Reason), context.DeadlineExceeded))
			} else {
				errOut = review.WrapError(review.ClassUnavailable, "engine.attempt", errors.New(safeText(failure.Reason)))
			}
		}
		if blockReason != "" {
			class := review.ErrorClassOf(errOut)
			if class == "" || class == review.ClassInternal {
				class = review.ClassUnavailable
			}
			errOut = review.WrapError(class, "engine.failover", fmt.Errorf("failover blocked: %s: %w", safeText(blockReason), errOut))
		}
		published := false
		if pubErr := e.maybePublish(ctx, request, final, opts, observer); pubErr != nil {
			// Failure publication is secondary to preserving the original failure class.
			_ = pubErr
		} else if opts.AuthorizePublish && e.opts.Publisher != nil && ctx.Err() == nil {
			published = true
		}
		notify("complete", "review failed", attempt, &current)
		return RunOutcome{Result: final, ExitCode: ExitCodeFor(errOut), Published: published}, errOut
	}
}

func (e *Engine) composePrompt(request review.ReviewRequest, material review.ReviewContext) (string, error) {
	input := prompt.Input{
		Request:             request,
		Context:             material,
		ProjectInstructions: e.opts.Prompt.ProjectInstructions,
		Focus:               e.opts.Prompt.Focus,
		InstructionsFile:    e.opts.Prompt.InstructionsFile,
		BackendGuidance:     e.opts.Prompt.BackendGuidance,
	}
	composed, err := e.compose(input)
	if err != nil {
		if review.ErrorClassOf(err) == review.ClassInternal {
			return "", review.WrapError(review.ClassInvalidRequest, "engine.prompt", err)
		}
		return "", err
	}
	return composed, nil
}

// TrustedInstructions extracts the trusted portion of a prompt composed by
// prompt.Compose, excluding the delimited untrusted material block while
// retaining the fixed output contract.
func TrustedInstructions(composed string) string {
	const untrustedHeading = "\n## Untrusted Review Material\n"
	const contractHeading = "\n## Output Contract\n"
	const markerPrefix = "FRESHAYES_UNTRUSTED_MATERIAL"
	untrusted := strings.Index(composed, untrustedHeading)
	if untrusted < 0 {
		return composed
	}
	trusted := composed[:untrusted]
	rest := composed[untrusted:]
	// prompt.Compose delimits the untrusted block with a marker chosen so it
	// cannot occur inside untrusted material. Locate the matching closing
	// delimiter before looking for the output contract; otherwise untrusted
	// text containing a "## Output Contract" heading could be promoted into
	// the trusted instructions.
	openRel := strings.Index(rest, "\n<<<")
	if openRel < 0 {
		return trusted
	}
	markerStart := openRel + len("\n<<<")
	markerEndRel := strings.Index(rest[markerStart:], ">>>\n")
	if markerEndRel < 0 {
		return trusted
	}
	marker := rest[markerStart : markerStart+markerEndRel]
	if !strings.HasPrefix(marker, markerPrefix) {
		return trusted
	}
	closing := "\n<<<END_" + marker + ">>>\n"
	afterOpen := markerStart + markerEndRel + len(">>>\n")
	closeRel := strings.Index(rest[afterOpen:], closing)
	if closeRel < 0 {
		return trusted
	}
	tail := rest[afterOpen+closeRel+len(closing):]
	if contract := strings.Index(tail, contractHeading); contract >= 0 {
		trusted += tail[contract:]
	}
	return trusted
}

func (e *Engine) parseResponse(result review.ExecutionResult) (review.ExecutionResult, error) {
	parsed, err := e.parser.Parse(result.Markdown, output.ParseOptions{Diagnostics: e.opts.Diagnostics})
	if err != nil {
		if review.ErrorClassOf(err) == review.ClassInternal {
			return review.ExecutionResult{}, review.WrapError(review.ClassIncomplete, "engine.parse", err)
		}
		return review.ExecutionResult{}, err
	}
	if parsed.Status == "" {
		parsed.Status = review.StatusCompleted
	}
	if parsed.Status != review.StatusCompleted {
		return parsed, review.WrapError(review.ClassIncomplete, "engine.parse", errors.New("parser returned an incomplete result"))
	}
	if parsed.Summary == "" {
		parsed.Summary = result.Summary
	}
	if len(parsed.Findings) == 0 && len(result.Findings) > 0 {
		parsed.Findings = append([]review.Finding(nil), result.Findings...)
	}
	parsed.Limitations = mergeUniqueStrings(parsed.Limitations, result.Limitations)
	parsed.Markdown = result.Markdown
	if parsed.Verdict == "" {
		parsed.Verdict = review.VerdictComment
	}
	return parsed, nil
}

func (e *Engine) completeResult(parsed review.ExecutionResult, attempts []review.Attempt, material review.ReviewContext) (review.ReviewResult, error) {
	limitations := mergeUniqueStrings(parsed.Limitations, material.Limitations)
	findings := append([]review.Finding(nil), parsed.Findings...)
	verdict := parsed.Verdict
	if verdict == "" {
		verdict = review.VerdictComment
	}
	if verdict == review.VerdictPass && (len(findings) > 0 || len(limitations) > 0) {
		verdict = review.VerdictComment
		limitations = appendUniqueString(limitations, "approval withheld because findings or limitations were reported")
	}
	final := review.ReviewResult{
		Status:      review.StatusCompleted,
		Verdict:     verdict,
		Summary:     parsed.Summary,
		Findings:    findings,
		Limitations: limitations,
		Attempts:    append([]review.Attempt(nil), attempts...),
		Markdown:    parsed.Markdown,
	}.Normalize()
	if err := final.Validate(); err != nil {
		return review.ReviewResult{}, review.WrapError(review.ClassIncomplete, "engine.aggregate", err)
	}
	return final, nil
}

func (e *Engine) failoverEligible(result review.ExecutionResult, err error) bool {
	if e.failover != nil {
		return e.failover(result, err)
	}
	return defaultFailoverEligible(result, err)
}

func (e *Engine) checkUntouched(ctx context.Context, dir, expectedHeadOID string) (bool, string, error) {
	if strings.TrimSpace(dir) == "" || e.worktree == nil {
		return true, "", nil
	}
	state, err := e.worktree.CheckWorktree(ctx, dir, expectedHeadOID)
	if err != nil {
		return false, "workspace could not be verified: " + safeText(err.Error()), err
	}
	if !state.Clean {
		reason := strings.TrimSpace(state.Reason)
		if reason == "" {
			reason = "review checkout was modified during the attempt"
		}
		return false, reason, nil
	}
	return true, "", nil
}

// ActionInvocation is isolated prepared state for an external Action-backed
// execution. Call ResumeAction or Close exactly once.
type ActionInvocation struct {
	Request   review.ReviewRequest
	Execution review.ExecutionRequest
	Route     RoutePlan
	Prepared  PreparedAction `json:"-"`

	engine     *Engine
	material   review.ReviewContext
	opts       RunOptions
	preparedAt time.Time
	closed     bool
}

// Close releases prepared resources. Repeated calls are safe.
func (a *ActionInvocation) Close() error {
	if a == nil || a.closed {
		return nil
	}
	a.closed = true
	if a.Prepared == nil {
		return nil
	}
	prepared := a.Prepared
	a.Prepared = nil
	return prepared.Close()
}

// PrepareAction runs the local preparation phase for an Action-backed
// execution (for example Claude Code Action) without starting a model call.
func (e *Engine) PrepareAction(ctx context.Context, request review.ReviewRequest, opts RunOptions, observer review.Observer) (*ActionInvocation, error) {
	if e == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("engine is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if e.opts.Action == nil {
		return nil, review.WrapError(review.ClassUnsupported, "engine.PrepareAction", errors.New("action bridge is not configured"))
	}
	opts = cloneRunOptions(opts)
	if opts.TimeoutOverride < 0 || opts.StepBudget < 0 {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.PrepareAction", errors.New("limits must not be negative"))
	}
	if err := request.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.PrepareAction", err)
	}
	if opts.AutoFix && !opts.FixAuthorized {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.fix", errors.New("auto-fix requires explicit authorization"))
	}
	if e.opts.Source == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("input source is not configured"))
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	review.NotifyObserver(observer, review.Progress{Stage: "collect", Message: "collecting review material"})
	material, err := e.opts.Source.Collect(ctx, request)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, wrapContextError("engine.collect", ctxErr)
		}
		if review.ErrorClassOf(err) == review.ClassInternal {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
		}
		return nil, err
	}
	if err := material.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.collect", err)
	}
	material = cloneReviewContext(material)
	composed, err := e.composePrompt(request, material)
	if err != nil {
		return nil, err
	}
	instructions := TrustedInstructions(composed)
	if strings.TrimSpace(instructions) == "" {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.prompt", errors.New("composed prompt has no trusted instructions"))
	}
	routeInput := RouteInput{
		ExplicitProvider:    opts.ExplicitProvider,
		ExplicitModel:       opts.ExplicitModel,
		RepoProvider:        opts.RepoProvider,
		RepoModel:           opts.RepoModel,
		Excludes:            append([]string(nil), opts.Excludes...),
		Check:               opts.Check,
		RequireAuth:         true,
		AllowWrite:          opts.AutoFix && opts.FixAuthorized,
		RequiredMedia:       requiredMediaTypes(material),
		EstimatedInputBytes: estimateInputBytes(instructions, material),
	}
	route, err := e.PlanRoute(ctx, routeInput)
	if err != nil {
		return nil, err
	}
	if opts.AutoFix {
		if err := validateAutoFixTarget(material, route, opts); err != nil {
			return nil, err
		}
	}
	timeout := route.TimeoutSeconds
	if opts.TimeoutOverride > 0 {
		if override := int(opts.TimeoutOverride / time.Second); override > 0 && override < timeout {
			timeout = override
		}
	}
	if opts.StepBudget > 0 {
		remaining := opts.StepBudget - StepBudgetReserve
		if remaining < MinimumAttemptBudget {
			return nil, review.WrapError(review.ClassUnavailable, "engine.budget",
				fmt.Errorf("the %ds step budget leaves no room for a review attempt", durationSeconds(opts.StepBudget)))
		}
		if narrowed := durationSeconds(remaining); narrowed > 0 && narrowed < timeout {
			timeout = narrowed
		}
	}
	route.TimeoutSeconds = timeout
	execRequest := review.ExecutionRequest{
		RequestID:      request.ID,
		Model:          route.Model,
		Instructions:   instructions,
		Context:        cloneReviewContext(material),
		TimeoutSeconds: timeout,
	}
	if err := execRequest.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.attempt", err)
	}
	prepareCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	prepared, prepareErr := e.opts.Action.PrepareAction(prepareCtx, execRequest)
	prepareCtxErr := prepareCtx.Err()
	cancel()
	if prepareErr == nil && ctx.Err() != nil {
		if prepared != nil {
			_ = prepared.Close()
		}
		return nil, wrapContextError("engine.PrepareAction", ctx.Err())
	}
	if prepareCtxErr == context.DeadlineExceeded && (prepareErr == nil || !isTimeoutError(prepareErr)) {
		if prepared != nil {
			_ = prepared.Close()
		}
		return nil, review.WrapError(review.ClassTimeout, "engine.PrepareAction",
			fmt.Errorf("action preparation hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
	}
	if prepareErr != nil {
		if prepared != nil {
			_ = prepared.Close()
		}
		if review.ErrorClassOf(prepareErr) == review.ClassInternal {
			prepareErr = review.WrapError(review.ClassInternal, "engine.PrepareAction", prepareErr)
		}
		return nil, prepareErr
	}
	if prepared == nil {
		return nil, review.WrapError(review.ClassInternal, "engine.PrepareAction", errors.New("action prepare returned nil preparation"))
	}
	review.NotifyObserver(observer, review.Progress{
		Stage: "prepare", Message: "prepared Action-backed invocation",
		Backend: route.BackendID, Model: route.Model.String(),
	})
	return &ActionInvocation{
		Request:    request,
		Execution:  execRequest,
		Route:      route,
		Prepared:   prepared,
		engine:     e,
		material:   material,
		opts:       opts,
		preparedAt: e.clock.Now(),
	}, nil
}

// ResumeAction finalizes external Action evidence for a prepared invocation.
func (e *Engine) ResumeAction(ctx context.Context, inv *ActionInvocation, completion ActionCompletion, observer review.Observer) (RunOutcome, error) {
	if e == nil || inv == nil || inv.engine != e {
		err := review.WrapError(review.ClassInvalidRequest, "engine.ResumeAction", errors.New("invalid action invocation"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if e.opts.Action == nil {
		err := review.WrapError(review.ClassUnsupported, "engine.ResumeAction", errors.New("action bridge is not configured"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if inv.closed || inv.Prepared == nil {
		err := review.WrapError(review.ClassInvalidRequest, "engine.ResumeAction", errors.New("action invocation is already closed"))
		return RunOutcome{ExitCode: ExitCodeFor(err)}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if observer == nil {
		observer = e.opts.Observer
	}
	timeout := inv.Execution.TimeoutSeconds
	if timeout <= 0 {
		timeout = inv.Route.TimeoutSeconds
	}
	if timeout <= 0 {
		timeout = 1
	}
	prepared := inv.Prepared
	inv.Prepared = nil
	inv.closed = true
	attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	result, execErr := e.opts.Action.ResumeAction(attemptCtx, inv.Execution, prepared, completion)
	parentErr := ctx.Err()
	parentCanceled := parentErr != nil
	timedOut := !parentCanceled && attemptCtx.Err() == context.DeadlineExceeded
	cancel()
	_ = prepared.Close()
	durationMS := durationMilliseconds(e.clock.Now().Sub(inv.preparedAt))

	if parentCanceled {
		var err error
		if errors.Is(parentErr, context.DeadlineExceeded) {
			err = review.WrapError(review.ClassTimeout, "engine.ResumeAction", parentErr)
		} else {
			err = review.WrapError(review.ClassCanceled, "engine.ResumeAction", context.Canceled)
		}
		final := failedReviewResult(nil, &inv.material)
		return RunOutcome{Result: final, ExitCode: ExitCodeFor(err)}, err
	}
	if timedOut && (execErr == nil || !isTimeoutError(execErr)) {
		execErr = review.WrapError(review.ClassTimeout, "engine.ResumeAction",
			fmt.Errorf("action resume hit the %ds per-attempt timeout: %w", timeout, context.DeadlineExceeded))
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: fmt.Sprintf("attempt timed out after %ds", timeout)}
	}
	if execErr == nil && result.Status == "" {
		execErr = review.WrapError(review.ClassIncomplete, "engine.ResumeAction", errors.New("action resume returned no execution result"))
	}
	if execErr == nil && result.Status == review.StatusSkipped {
		execErr = review.WrapError(review.ClassIncomplete, "engine.ResumeAction", errors.New("action skipped the review"))
		result = review.ExecutionResult{Status: review.StatusFailed, Reason: "action skipped the review"}
	}
	var parsed review.ExecutionResult
	if execErr == nil && result.Status == review.StatusCompleted {
		parsed, execErr = e.parseResponse(result)
		if execErr != nil {
			result = review.ExecutionResult{Status: review.StatusFailed, Reason: failureReason(execErr, review.ExecutionResult{})}
		}
	}
	if execErr == nil && result.Status == review.StatusCompleted && parsed.Status == review.StatusCompleted {
		attempts := []review.Attempt{{
			Backend: inv.Route.BackendID, Model: inv.Route.Model,
			Status: review.StatusCompleted, Verdict: parsed.Verdict, DurationMilliseconds: durationMS,
		}}
		final, finishErr := e.completeResult(parsed, attempts, inv.material)
		if finishErr != nil {
			return RunOutcome{Result: failedReviewResult(attempts, &inv.material), ExitCode: ExitCodeFor(finishErr)}, finishErr
		}
		outcome := RunOutcome{Result: final, ExitCode: ExitSuccess}
		if err := e.maybePublish(ctx, inv.Request, final, inv.opts, observer); err != nil {
			outcome.ExitCode = ExitCodeFor(err)
			return outcome, err
		}
		if inv.opts.AuthorizePublish && e.opts.Publisher != nil {
			outcome.Published = true
		}
		return outcome, nil
	}
	failure := result
	if failure.Status == review.StatusCompleted {
		failure.Status = review.StatusFailed
	}
	if failure.Reason == "" {
		failure.Reason = failureReason(execErr, failure)
	}
	attempts := []review.Attempt{{
		Backend: inv.Route.BackendID, Model: inv.Route.Model,
		Status: review.StatusFailed, Reason: safeText(failure.Reason), DurationMilliseconds: durationMS,
	}}
	final := failedReviewResult(attempts, &inv.material)
	errOut := execErr
	if errOut == nil {
		if isTimeoutFailure(failure, nil) {
			errOut = review.WrapError(review.ClassTimeout, "engine.ResumeAction", fmt.Errorf("%s: %w", safeText(failure.Reason), context.DeadlineExceeded))
		} else {
			errOut = review.WrapError(review.ClassUnavailable, "engine.ResumeAction", errors.New(safeText(failure.Reason)))
		}
	}
	published := false
	if pubErr := e.maybePublish(ctx, inv.Request, final, inv.opts, observer); pubErr != nil {
		_ = pubErr
	} else if inv.opts.AuthorizePublish && e.opts.Publisher != nil && ctx.Err() == nil {
		published = true
	}
	return RunOutcome{Result: final, ExitCode: ExitCodeFor(errOut), Published: published}, errOut
}

func (e *Engine) maybePublish(ctx context.Context, request review.ReviewRequest, result review.ReviewResult, opts RunOptions, observer review.Observer) error {
	if !opts.AuthorizePublish || e.opts.Publisher == nil {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	review.NotifyObserver(observer, review.Progress{Stage: "publish", Message: "publishing review result"})
	if err := e.opts.Publisher.Publish(ctx, request, result); err != nil {
		return review.WrapError(review.ClassPublish, "engine.publish", err)
	}
	return nil
}

func validateAutoFixTarget(material review.ReviewContext, route RoutePlan, opts RunOptions) error {
	const op = "engine.fix"
	if material.Git == nil {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a validated Git target"))
	}
	if err := material.Git.Validate(); err != nil {
		return review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if strings.TrimSpace(material.Workspace) == "" {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a review workspace"))
	}
	info, err := os.Stat(material.Workspace)
	if err != nil || !info.IsDir() {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix workspace is not an accessible directory"))
	}
	grant := opts.FixGrant
	if !policy.ValidCommitOID(grant.HeadOID) {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix requires a validated head commit"))
	}
	if grant.HeadOID != material.Git.HeadSHA {
		return review.WrapError(review.ClassUnsupported, op, errors.New("auto-fix grant head does not match the review Git target"))
	}
	validated := policy.ValidateFixForBackend(grant, true, true, route.BackendID)
	if !validated.AllowFix {
		reason := validated.DenyReason
		if strings.TrimSpace(reason) == "" {
			reason = string(validated.Reason)
		}
		return review.WrapError(review.ClassUnsupported, op, fmt.Errorf("auto-fix is not authorized for this backend or target: %s", safeText(reason)))
	}
	return nil
}

func buildPreview(route RoutePlan, composed, instructions string, material review.ReviewContext, opts RunOptions) Preview {
	digest := sha256.Sum256([]byte(composed))
	preview := Preview{
		Provider:          route.Selection.Provider,
		Harness:           route.Selection.Harness,
		Model:             route.Selection.Model,
		Effort:            route.Selection.Effort,
		Source:            route.Selection.Source,
		Backend:           route.BackendID,
		TimeoutSeconds:    route.TimeoutSeconds,
		AutoFix:           opts.AutoFix,
		DryRun:            true,
		PromptFile:        route.Resolved.Harness.PromptFile,
		PromptBytes:       len(composed),
		PromptSHA256:      hex.EncodeToString(digest[:]),
		InstructionsBytes: len(instructions),
		Excluded:          normalizeExcludes(opts.Excludes),
		Capabilities:      route.Capabilities,
		Limitations:       append([]string(nil), material.Limitations...),
		Input: InputPreview{
			Git:            cloneGitScope(material.Git),
			Limitations:    append([]string(nil), material.Limitations...),
			WorkspaceGiven: strings.TrimSpace(material.Workspace) != "",
		},
	}
	for _, block := range material.Text {
		preview.Input.Text = append(preview.Input.Text, TextPreview{
			Label: safeLabel(block.Label),
			Bytes: len(block.Text),
		})
	}
	for _, attachment := range material.Attachments {
		preview.Input.Attachments = append(preview.Input.Attachments, AttachmentPreview{
			Name:      safeLabel(attachment.Name),
			MediaType: strings.ToLower(strings.TrimSpace(attachment.MediaType)),
			SizeBytes: attachment.SizeBytes,
			SHA256:    attachment.SHA256,
		})
	}
	return preview
}

func requiredMediaTypes(material review.ReviewContext) []string {
	out := make([]string, 0, len(material.Attachments))
	seen := make(map[string]bool, len(material.Attachments))
	for _, attachment := range material.Attachments {
		media := strings.ToLower(strings.TrimSpace(attachment.MediaType))
		if media != "" && !seen[media] {
			seen[media] = true
			out = append(out, media)
		}
	}
	return out
}

func estimateInputBytes(instructions string, material review.ReviewContext) int64 {
	total := int64(len(instructions))
	for _, block := range material.Text {
		total += int64(len(block.Label) + len(block.Text) + 16)
	}
	if material.Git != nil {
		total += int64(len(material.Git.BaseSHA) + len(material.Git.HeadSHA) + len(material.Git.MergeBase) + 128)
	}
	for _, limitation := range material.Limitations {
		total += int64(len(limitation) + 3)
	}
	for _, attachment := range material.Attachments {
		total += attachment.SizeBytes
		total += int64(len(attachment.Name) + len(attachment.MediaType) + len(attachment.SHA256) + 64)
	}
	return total
}

func failedReviewResult(attempts []review.Attempt, material *review.ReviewContext) review.ReviewResult {
	result := review.ReviewResult{
		Status:   review.StatusFailed,
		Attempts: append([]review.Attempt(nil), attempts...),
	}
	if material != nil && len(material.Limitations) > 0 {
		result.Limitations = append([]string(nil), material.Limitations...)
	}
	return result.Normalize()
}

// ExitCodeFor maps an engine outcome error to the stable process exit code.
func ExitCodeFor(err error) int {
	if err == nil {
		return ExitSuccess
	}
	if errors.Is(err, ErrHandoff) {
		return ExitHandoff
	}
	switch review.ErrorClassOf(err) {
	case review.ClassInvalidRequest, review.ClassUnsupported:
		return ExitUsage
	case review.ClassTimeout:
		return ExitTimeout
	case review.ClassCanceled:
		return ExitCanceled
	default:
		return ExitFailure
	}
}

func cloneRunOptions(opts RunOptions) RunOptions {
	opts.Excludes = append([]string(nil), opts.Excludes...)
	if opts.ActionCompletion != nil {
		completion := *opts.ActionCompletion
		completion.Stdout = append([]byte(nil), opts.ActionCompletion.Stdout...)
		completion.Stderr = append([]byte(nil), opts.ActionCompletion.Stderr...)
		opts.ActionCompletion = &completion
	}
	return opts
}

func cloneReviewContext(context review.ReviewContext) review.ReviewContext {
	out := context
	out.Text = make([]review.LabeledText, len(context.Text))
	copy(out.Text, context.Text)
	out.Attachments = make([]review.Attachment, len(context.Attachments))
	copy(out.Attachments, context.Attachments)
	out.Limitations = append([]string(nil), context.Limitations...)
	out.Git = cloneGitScope(context.Git)
	return out
}

func cloneGitScope(scope *review.GitScope) *review.GitScope {
	if scope == nil {
		return nil
	}
	copied := *scope
	return &copied
}

func mergeUniqueStrings(base, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]bool, len(base)+len(extra))
	for _, list := range [][]string{base, extra} {
		for _, value := range list {
			trimmed := strings.TrimSpace(value)
			if trimmed == "" || seen[trimmed] {
				continue
			}
			seen[trimmed] = true
			out = append(out, value)
		}
	}
	return out
}

func safeReason(err error, result review.ExecutionResult) string {
	reason := strings.TrimSpace(result.Reason)
	if reason == "" && err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = "review attempt failed"
	}
	return safeText(reason)
}

func failureReason(err error, result review.ExecutionResult) string {
	return safeReason(err, result)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var tokenRedactor = rt.NewRedactor()

func safeText(value string) string {
	if value == "" {
		return ""
	}
	value = tokenRedactor.Redact(value)
	var b strings.Builder
	lastSpace := false
	for _, r := range value {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || unicode.IsSpace(r):
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		case r < 0x20 || r == 0x7f:
			continue
		default:
			b.WriteRune(r)
			lastSpace = false
		}
		if b.Len() >= 512 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func safeLabel(value string) string {
	cleaned := safeText(value)
	if len(cleaned) > 200 {
		cleaned = cleaned[:197] + "..."
	}
	return cleaned
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrTimeout) || review.ErrorClassOf(err) == review.ClassTimeout
}

func durationSeconds(value time.Duration) int {
	if value <= 0 {
		return 0
	}
	return int(value / time.Second)
}

func durationSecondsClamped(value time.Duration) int {
	if value <= 0 {
		return 0
	}
	return durationSeconds(value)
}

func durationMilliseconds(value time.Duration) int64 {
	if value <= 0 {
		return 0
	}
	ms := value.Milliseconds()
	if ms <= 0 {
		ms = 1
	}
	return ms
}
