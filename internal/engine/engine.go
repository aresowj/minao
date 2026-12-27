package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/prompt"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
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
type PromptComposer func(input prompt.Input) (prompt.Composition, error)

// BackendResolver constructs a backend for a resolved provider and the selected
// route model.
type BackendResolver func(provider.ResolvedProvider, string) (review.Backend, error)

// NormalizeBackendResolver validates a BackendFor option value and adapts the
// supported one- and two-argument resolver signatures into a BackendResolver.
// A typed nil function or unsupported value is rejected.
func NormalizeBackendResolver(value any) (BackendResolver, error) {
	if value == nil {
		return nil, nil
	}
	switch resolve := value.(type) {
	case BackendResolver:
		if resolve == nil {
			return nil, errors.New("backend resolver must not be a nil function")
		}
		return resolve, nil
	case func(provider.ResolvedProvider, string) (review.Backend, error):
		if resolve == nil {
			return nil, errors.New("backend resolver must not be a nil function")
		}
		return BackendResolver(resolve), nil
	case func(provider.ResolvedProvider) (review.Backend, error):
		if resolve == nil {
			return nil, errors.New("backend resolver must not be a nil function")
		}
		return func(rp provider.ResolvedProvider, _ string) (review.Backend, error) {
			return resolve(rp)
		}, nil
	default:
		return nil, fmt.Errorf("unsupported backend resolver type %T", value)
	}
}

// PromptOptions configures the trusted layers supplied to the prompt composer.
type PromptOptions struct {
	ProjectInstructions string
	Focus               string
	Criteria            string
	InstructionsFile    *prompt.InstructionsFile
	BackendGuidance     string
}

// Options configures an Engine. All external effects are injected ports.
type Options struct {
	Registry  *provider.Registry
	Discovery provider.Discovery
	Source    review.InputSource
	Backends  map[string]review.Backend
	// BackendFor overrides backend construction. It accepts either
	// func(provider.ResolvedProvider) (review.Backend, error) or
	// func(provider.ResolvedProvider, string) (review.Backend, error), where
	// the second argument is the selected route model. New validates and
	// rejects typed nil functions and unsupported values.
	BackendFor         any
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
	// Profile is the validated selected review profile, when configured. Its
	// primary candidate and fallback list are used only when no explicit or
	// repository override is set.
	Profile          *provider.ResolvedProfile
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
	backendResolver   BackendResolver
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
		opts.ComposePrompt = prompt.ComposeParts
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
	backendResolver, err := NormalizeBackendResolver(opts.BackendFor)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, err)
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
		backendResolver:   backendResolver,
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

func (e *Engine) backendFor(rp provider.ResolvedProvider, model string) (review.Backend, error) {
	if e.backendResolver != nil {
		backend, err := e.backendResolver(rp, model)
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

// RunOutcome is the complete result of Run.
type RunOutcome struct {
	Result    review.ReviewResult `json:"result"`
	Preview   *Preview            `json:"preview,omitempty"`
	Handoff   bool                `json:"handoff,omitempty"`
	Published bool                `json:"published,omitempty"`
	ExitCode  int                 `json:"exit_code"`
}

func cloneRunOptions(opts RunOptions) RunOptions {
	opts.Excludes = append([]string(nil), opts.Excludes...)
	if opts.Profile != nil {
		profile := opts.Profile.Clone()
		opts.Profile = &profile
	}
	if opts.ActionCompletion != nil {
		completion := *opts.ActionCompletion
		completion.Stdout = append([]byte(nil), opts.ActionCompletion.Stdout...)
		completion.Stderr = append([]byte(nil), opts.ActionCompletion.Stderr...)
		opts.ActionCompletion = &completion
	}
	return opts
}

func applyProfileRunLimits(opts RunOptions) RunOptions {
	if opts.Profile == nil {
		return opts
	}
	if opts.MaxAttempts == 0 && opts.Profile.MaxAttempts > 0 {
		opts.MaxAttempts = opts.Profile.MaxAttempts
	}
	if opts.Profile.TotalBudgetSeconds > 0 {
		budget := time.Duration(opts.Profile.TotalBudgetSeconds) * time.Second
		if opts.StepBudget == 0 || (opts.StepBudget > 0 && budget < opts.StepBudget) {
			opts.StepBudget = budget
		}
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
