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
	"github.com/aresowj/minao/internal/rules"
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
// PathRules are trusted base rules inherited by the selected profile and
// matched against the review context's changed paths per run.
type PromptOptions struct {
	ProjectInstructions string
	PathRules           []rules.Rule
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
	BackendFor any
	// Profile is the immutable validated resolved profile used by default for
	// routing, prompt layers, and run limits. New clones and validates it.
	Profile *provider.ResolvedProfile
	// ProfileName is the trusted configured name of Profile included in safe
	// previews. It is never treated as executable policy.
	ProfileName        string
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
	// Profile is the validated selected review profile, when configured. It
	// overrides Options.Profile for this run. Its primary candidate and
	// fallback list are used only when no explicit or repository override is
	// set.
	Profile *provider.ResolvedProfile
	// ProfileName is the trusted configured name to report for a run-level
	// Profile in safe previews.
	ProfileName     string
	Excludes        []string
	Check           provider.CheckOptions
	MaxAttempts     int
	StepBudget      time.Duration
	TimeoutOverride time.Duration
	DryRun          bool
	// PreviewFiles opts a dry run into a bounded, redacted text preview of
	// collected material. It never affects backend execution.
	PreviewFiles     bool
	OfferHandoff     bool
	AutoFix          bool
	FixAuthorized    bool
	FixGrant         policy.FixGrant
	AuthorizePublish bool
	ActionCompletion *ActionCompletion
}

// effectiveProfile is the validated, canonical routing and prompt policy
// derived from a resolved review profile.
type effectiveProfile struct {
	name    string
	profile provider.ResolvedProfile
	policy  provider.RoutingPolicy
}

func cloneFallbackEntries(entries []provider.FallbackEntry) []provider.FallbackEntry {
	if entries == nil {
		return nil
	}
	out := make([]provider.FallbackEntry, len(entries))
	copy(out, entries)
	return out
}

func resolveEffectiveProfile(reg *provider.Registry, input provider.ResolvedProfile) (effectiveProfile, error) {
	if reg == nil {
		return effectiveProfile{}, errors.New("registry is nil")
	}
	raw := provider.ReviewProfile{
		Provider:              input.Provider,
		Model:                 input.Model,
		Effort:                input.Effort,
		Focus:                 input.Focus,
		Criteria:              input.Criteria,
		PathRules:             rules.Clone(input.PathRules),
		MaxAttempts:           input.MaxAttempts,
		AttemptTimeoutSeconds: input.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    input.TotalBudgetSeconds,
		BlockingSeverity:      input.BlockingSeverity,
		IncompleteReview:      input.IncompleteReview,
	}
	if input.FallbackExplicit || input.FallbackList != nil {
		raw.FallbackList = make([]provider.FallbackEntry, len(input.FallbackList))
		copy(raw.FallbackList, input.FallbackList)
	}
	resolved, err := provider.ResolveProfile(reg, raw)
	if err != nil {
		return effectiveProfile{}, err
	}
	return effectiveProfile{
		profile: resolved,
		policy: provider.RoutingPolicy{
			FallbackList:          cloneFallbackEntries(resolved.FallbackList),
			MaxAttempts:           resolved.MaxAttempts,
			AttemptTimeoutSeconds: resolved.AttemptTimeoutSeconds,
			TotalBudgetSeconds:    resolved.TotalBudgetSeconds,
		},
	}, nil
}

func equalResolvedProfiles(a, b provider.ResolvedProfile) bool {
	if a.Provider != b.Provider || a.Model != b.Model || a.Effort != b.Effort ||
		a.Focus != b.Focus || a.Criteria != b.Criteria ||
		a.MaxAttempts != b.MaxAttempts || a.AttemptTimeoutSeconds != b.AttemptTimeoutSeconds ||
		a.TotalBudgetSeconds != b.TotalBudgetSeconds || a.BlockingSeverity != b.BlockingSeverity ||
		a.IncompleteReview != b.IncompleteReview || len(a.FallbackList) != len(b.FallbackList) {
		return false
	}
	for i := range a.FallbackList {
		if a.FallbackList[i] != b.FallbackList[i] {
			return false
		}
	}
	if len(a.PathRules) != len(b.PathRules) {
		return false
	}
	for i := range a.PathRules {
		if !equalPathRule(a.PathRules[i], b.PathRules[i]) {
			return false
		}
	}
	return true
}

func equalRuleStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalPathRule(a, b rules.Rule) bool {
	return a.ID == b.ID && a.Instructions == b.Instructions &&
		equalRuleStrings(a.Paths, b.Paths) && equalRuleStrings(a.ExcludePaths, b.ExcludePaths)
}

func validateEffectivePathRules(base []rules.Rule, profile provider.ResolvedProfile) error {
	if _, err := rules.Merge(base, profile.PathRules); err != nil {
		return err
	}
	return nil
}

func (e *Engine) effectiveProfile(runProfile *provider.ResolvedProfile, runName string) (*effectiveProfile, error) {
	if e == nil || e.registry == nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "engine.profile", errors.New("registry is nil"))
	}
	if runProfile != nil {
		resolved, err := resolveEffectiveProfile(e.registry, *runProfile)
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.profile", err)
		}
		if err := validateEffectivePathRules(e.opts.Prompt.PathRules, resolved.profile); err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.profile", fmt.Errorf("effective pathRules: %w", err))
		}
		name := strings.TrimSpace(runName)
		if name == "" && e.profile != nil && equalResolvedProfiles(e.profile.profile, resolved.profile) {
			name = e.profile.name
		}
		resolved.name = name
		return &resolved, nil
	}
	if e.profile != nil {
		cloned := *e.profile
		cloned.profile = cloned.profile.Clone()
		cloned.policy = cloned.policy.Clone()
		return &cloned, nil
	}
	return nil, nil
}

func applyProfileLimits(opts *RunOptions, profile *effectiveProfile) {
	if opts == nil || profile == nil {
		return
	}
	if opts.MaxAttempts == 0 && profile.profile.MaxAttempts > 0 {
		opts.MaxAttempts = profile.profile.MaxAttempts
	}
}

func mergeTrustedProfileText(profileText, explicit string) string {
	trimmedProfile := strings.TrimSpace(profileText)
	if trimmedProfile == "" {
		return explicit
	}
	trimmedExplicit := strings.TrimSpace(explicit)
	if trimmedExplicit == "" {
		return profileText
	}
	if trimmedExplicit == trimmedProfile || strings.Contains(trimmedExplicit, trimmedProfile) {
		return explicit
	}
	return trimmedProfile + "\n\n" + trimmedExplicit
}

func (e *Engine) promptOptionsFor(profile *effectiveProfile) PromptOptions {
	opts := e.opts.Prompt
	if profile == nil {
		return opts
	}
	opts.Focus = mergeTrustedProfileText(profile.profile.Focus, opts.Focus)
	opts.Criteria = mergeTrustedProfileText(profile.profile.Criteria, opts.Criteria)
	return opts
}

func (e *Engine) matchedPathRules(profile *effectiveProfile, material review.ReviewContext) ([]rules.Matched, error) {
	base := rules.Clone(e.opts.Prompt.PathRules)
	if profile != nil && len(profile.profile.PathRules) > 0 {
		merged, err := rules.Merge(base, profile.profile.PathRules)
		if err != nil {
			return nil, err
		}
		base = merged
	}
	changes := make([]rules.Change, 0, len(material.Changes))
	for _, change := range material.Changes {
		changes = append(changes, rules.Change{Status: change.Status, Path: change.Path, OldPath: change.OldPath})
	}
	return rules.Match(base, changes), nil
}

func matchedRuleList(matched []rules.Matched) []rules.Rule {
	if len(matched) == 0 {
		return nil
	}
	out := make([]rules.Rule, 0, len(matched))
	for _, item := range matched {
		out = append(out, item.Rule)
	}
	return rules.Clone(out)
}

func (e *Engine) composePromptFor(request review.ReviewRequest, material review.ReviewContext, profile *effectiveProfile) (prompt.Composition, []rules.Matched, error) {
	matched, err := e.matchedPathRules(profile, material)
	if err != nil {
		return prompt.Composition{}, nil, review.WrapError(review.ClassInvalidRequest, "engine.path_rules", err)
	}
	effective := e.promptOptionsFor(profile)
	effective.PathRules = matchedRuleList(matched)
	cloned := *e
	cloned.opts.Prompt = effective
	composed, err := cloned.composePrompt(request, material)
	if err != nil {
		return prompt.Composition{}, matched, err
	}
	return composed, matched, nil
}

func deadlineExpired(hasDeadline bool, deadline, now time.Time) bool {
	return hasDeadline && !now.Before(deadline)
}

// remainingRunBudget returns the tightest remaining bound from the active
// context deadline and an optional clock-based total run deadline.
func remainingRunBudget(ctx context.Context, hasBudget bool, budgetDeadline, now time.Time) (time.Duration, bool) {
	var remaining time.Duration
	set := false
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			remaining = time.Until(deadline)
			set = true
		}
	}
	if hasBudget {
		budgetRemaining := budgetDeadline.Sub(now)
		if !set || budgetRemaining < remaining {
			remaining = budgetRemaining
			set = true
		}
	}
	return remaining, set
}

func secondsFloor(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int(d / time.Second)
}

// attemptBudget narrows an integer per-attempt timeout to the remaining run
// budget and returns both the reported timeout and the context duration. The
// context duration can be sub-second when less than one second remains.
func attemptBudget(timeoutSeconds int, remaining time.Duration, hasRemaining bool) (int, time.Duration) {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 1
	}
	if !hasRemaining {
		return timeoutSeconds, time.Duration(timeoutSeconds) * time.Second
	}
	if remaining <= 0 {
		return timeoutSeconds, 0
	}
	if capped := secondsFloor(remaining); capped > 0 {
		if capped < timeoutSeconds {
			timeoutSeconds = capped
		}
	} else if timeoutSeconds > 1 {
		timeoutSeconds = 1
	}
	budget := time.Duration(timeoutSeconds) * time.Second
	if remaining < budget {
		budget = remaining
	}
	return timeoutSeconds, budget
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
	profile           *effectiveProfile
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
	if err := rules.ValidateEffective(opts.Prompt.PathRules); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("prompt pathRules: %w", err))
	}
	opts.Prompt.PathRules = rules.Clone(opts.Prompt.PathRules)
	opts.Run = cloneRunOptions(opts.Run)
	if opts.Run.Profile != nil {
		resolved, err := resolveEffectiveProfile(reg, *opts.Run.Profile)
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, op, err)
		}
		if err := validateEffectivePathRules(opts.Prompt.PathRules, resolved.profile); err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("run profile pathRules: %w", err))
		}
		normalized := resolved.profile.Clone()
		opts.Run.Profile = &normalized
	}
	opts.ProfileName = strings.TrimSpace(opts.ProfileName)
	if opts.Profile == nil {
		opts.ProfileName = ""
	}
	var engineProfile *effectiveProfile
	if opts.Profile != nil {
		resolved, err := resolveEffectiveProfile(reg, *opts.Profile)
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, op, err)
		}
		if err := validateEffectivePathRules(opts.Prompt.PathRules, resolved.profile); err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("profile pathRules: %w", err))
		}
		normalized := resolved.profile.Clone()
		opts.Profile = &normalized
		resolved.profile = normalized
		resolved.name = opts.ProfileName
		engineProfile = &resolved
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
		profile:           engineProfile,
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
	if e.opts.Profile != nil {
		profile := e.opts.Profile.Clone()
		copied.Profile = &profile
	}
	copied.Prompt.PathRules = rules.Clone(e.opts.Prompt.PathRules)
	if e.opts.Prompt.InstructionsFile != nil {
		file := *e.opts.Prompt.InstructionsFile
		copied.Prompt.InstructionsFile = &file
	}
	copied.Run = cloneRunOptions(e.opts.Run)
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
	opts.ProfileName = strings.TrimSpace(opts.ProfileName)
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
	out.Changes = append([]review.ChangedFile(nil), context.Changes...)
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
