package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/workspace"
)

const (
	// DefaultMaxAttempts bounds one failover chain and matches the legacy
	// run-with-failover ceiling.
	DefaultMaxAttempts = 4
	// StepBudgetReserve leaves room inside a workflow step for dependency
	// setup, publication, and cleanup.
	StepBudgetReserve = 120 * time.Second
	// MinimumAttemptBudget is the smallest useful per-attempt wall clock. A
	// later attempt is admitted with this floor and becomes the last attempt.
	MinimumAttemptBudget = 60 * time.Second
)

// Clock supplies wall-clock time so cumulative step budgets are deterministic
// in tests.
type Clock interface {
	Now() time.Time
}

// SystemClock uses time.Now.
type SystemClock struct{}

// Now returns the current wall clock time.
func (SystemClock) Now() time.Time { return time.Now() }

// ModelCapability is an explicit per-model capability declaration.
type ModelCapability struct {
	Capabilities review.Capabilities
	Known        bool
}

// ModelCapabilityResolver resolves capabilities that depend on the selected
// model rather than only on the harness. Unknown reports when vision or other
// model support has not been verified.
type ModelCapabilityResolver func(ctx context.Context, selection provider.Selection, backendID string) (ModelCapability, error)

// ModelCapabilitySource is implemented by backends that can narrow their
// declared capabilities for a particular model.
type ModelCapabilitySource interface {
	ModelCapabilities(model review.Model) (review.Capabilities, error)
}

// FailoverClassifier decides whether a failed attempt may hand off to another
// candidate. The default classifies only timeout plus quota, rate-limit, and
// auth failures.
type FailoverClassifier func(result review.ExecutionResult, err error) bool

// RouteInput describes one routing decision and the pre-model constraints that
// must be satisfied by an eligible candidate.
type RouteInput struct {
	ExplicitProvider string
	ExplicitModel    string
	RepoProvider     string
	RepoModel        string
	// Profile is the validated selected review profile, when configured. Its
	// primary candidate and fallback list are used only when no explicit or
	// repository override is set.
	Profile  *provider.ResolvedProfile
	Excludes []string
	Check    provider.CheckOptions

	// resolvedProfile carries an already validated immutable profile from
	// Run/PrepareAction so route planning shares one resolution.
	resolvedProfile *effectiveProfile

	// RequireAuth verifies credential/profile usability before selection.
	RequireAuth bool
	// AllowWrite permits a backend whose capabilities report read_only=false.
	AllowWrite bool
	// RequiredMedia lists attachment media types that must be declared by the
	// selected provider, backend, and model.
	RequiredMedia []string
	// EstimatedInputBytes is checked against the candidate's input cap.
	EstimatedInputBytes int64
}

// RoutePlan is a fully validated candidate ready to attempt. Backend is the
// injected adapter; it is never serialized in previews.
type RoutePlan struct {
	Selection      provider.Selection        `json:"selection"`
	Resolved       provider.ResolvedProvider `json:"-"`
	Backend        review.Backend            `json:"-"`
	BackendID      string                    `json:"backend"`
	Model          review.Model              `json:"model"`
	Capabilities   review.Capabilities       `json:"capabilities"`
	TimeoutSeconds int                       `json:"timeout_seconds"`
}

// RouteRejection records a candidate that passed provider validation but was
// not eligible for technical or credential reasons.
type RouteRejection struct {
	Provider string `json:"provider"`
	Harness  string `json:"harness,omitempty"`
	Model    string `json:"model,omitempty"`
	Reason   string `json:"reason"`
}

// ErrNoEligibleModel identifies exhaustion of the configured candidates.
var ErrNoEligibleModel = errors.New("engine: no eligible review model")

// NoEligibleModelError carries only secret-free routing diagnostics.
type NoEligibleModelError struct {
	Attempts   []provider.CandidateAttempt `json:"attempts,omitempty"`
	Rejections []RouteRejection            `json:"rejections,omitempty"`
	Excludes   []string                    `json:"excludes,omitempty"`
	Cause      error                       `json:"-"`
}

func (e *NoEligibleModelError) Error() string {
	if e == nil {
		return ErrNoEligibleModel.Error()
	}
	var b strings.Builder
	b.WriteString(ErrNoEligibleModel.Error())
	if e.Cause != nil {
		b.WriteString(": ")
		b.WriteString(e.Cause.Error())
	}
	for _, rejection := range e.Rejections {
		fmt.Fprintf(&b, "\n  - %s/%s: %s", rejection.Provider, rejection.Model, rejection.Reason)
	}
	for _, attempt := range e.Attempts {
		fmt.Fprintf(&b, "\n  - %s/%s: %s", attempt.Provider, attempt.Model, attempt.Reason)
	}
	return b.String()
}

// Is matches ErrNoEligibleModel.
func (e *NoEligibleModelError) Is(target error) bool {
	return target == ErrNoEligibleModel
}

// Unwrap exposes the underlying provider selection error.
func (e *NoEligibleModelError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WorktreeState reports whether a review attempt left its checkout untouched.
type WorktreeState struct {
	Clean       bool   `json:"clean"`
	HeadOID     string `json:"head_oid,omitempty"`
	HeadChanged bool   `json:"head_changed,omitempty"`
	Dirty       bool   `json:"dirty,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// WorktreeChecker verifies a checkout after an attempt before any handoff.
type WorktreeChecker interface {
	CheckWorktree(ctx context.Context, dir, expectedHeadOID string) (WorktreeState, error)
}

// WorktreeCheckerFunc adapts a function to WorktreeChecker.
type WorktreeCheckerFunc func(ctx context.Context, dir, expectedHeadOID string) (WorktreeState, error)

// CheckWorktree calls f.
func (f WorktreeCheckerFunc) CheckWorktree(ctx context.Context, dir, expectedHeadOID string) (WorktreeState, error) {
	if f == nil {
		return WorktreeState{Clean: true}, nil
	}
	return f(ctx, dir, expectedHeadOID)
}

type defaultWorktreeChecker struct{}

func (defaultWorktreeChecker) CheckWorktree(ctx context.Context, dir, expectedHeadOID string) (WorktreeState, error) {
	changes, err := workspace.DetectChanges(ctx, dir, expectedHeadOID)
	if err != nil {
		return WorktreeState{}, err
	}
	state := WorktreeState{
		Clean:       changes.Empty(),
		HeadOID:     changes.HeadOID,
		HeadChanged: changes.HeadChanged,
		Dirty:       changes.Dirty,
	}
	if !state.Clean {
		switch {
		case changes.HeadChanged:
			state.Reason = "review checkout HEAD changed during the attempt"
		case changes.Dirty:
			state.Reason = "review checkout was modified during the attempt"
		default:
			state.Reason = "review checkout was not left untouched"
		}
	}
	return state, nil
}

// PlanRoute resolves and validates one candidate. Explicit and repository
// selections never fall back; they are rejected when incompatible.
func (e *Engine) PlanRoute(ctx context.Context, input RouteInput) (RoutePlan, error) {
	if e == nil || e.registry == nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, "engine.PlanRoute", errors.New("registry is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RoutePlan{}, wrapContextError("engine.PlanRoute", err)
	}
	resolved, err := e.routeProfile(input)
	if err != nil {
		return RoutePlan{}, err
	}
	input = withResolvedProfile(input, resolved)
	if strings.TrimSpace(input.ExplicitProvider) != "" || strings.TrimSpace(input.ExplicitModel) != "" ||
		strings.TrimSpace(input.RepoProvider) != "" || strings.TrimSpace(input.RepoModel) != "" {
		sel, err := provider.ResolveProvider(ctx, e.registry, provider.ResolveInput{
			ExplicitProvider: input.ExplicitProvider,
			ExplicitModel:    input.ExplicitModel,
			RepoProvider:     input.RepoProvider,
			RepoModel:        input.RepoModel,
			Check:            input.Check,
		}, e.discovery)
		if err != nil {
			return RoutePlan{}, wrapProviderSelectionError("engine.PlanRoute", err)
		}
		return e.planSelection(ctx, sel, input, input.RequireAuth)
	}
	return e.planFallbackRoute(ctx, input)
}

// NextRoute resolves the next eligible fallback candidate after excludes. It
// never offers a repeated provider/model pair or a manual-only provider.
func (e *Engine) NextRoute(ctx context.Context, input RouteInput) (RoutePlan, error) {
	if e == nil || e.registry == nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, "engine.NextRoute", errors.New("registry is nil"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	input.ExplicitProvider = ""
	input.ExplicitModel = ""
	input.RepoProvider = ""
	input.RepoModel = ""
	resolved, err := e.routeProfile(input)
	if err != nil {
		return RoutePlan{}, err
	}
	input = withResolvedProfile(input, resolved)
	return e.planFallbackRoute(ctx, input)
}

func (e *Engine) routeProfile(input RouteInput) (*effectiveProfile, error) {
	if input.resolvedProfile != nil {
		return input.resolvedProfile, nil
	}
	if input.Profile != nil {
		resolved, err := resolveEffectiveProfile(e.registry, *input.Profile)
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, "engine.route.profile", err)
		}
		if resolved.name == "" && e.profile != nil && equalResolvedProfiles(e.profile.profile, resolved.profile) {
			resolved.name = e.profile.name
		}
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

func withResolvedProfile(input RouteInput, resolved *effectiveProfile) RouteInput {
	if resolved == nil {
		return input
	}
	canonical := resolved.profile.Clone()
	input.Profile = &canonical
	input.resolvedProfile = resolved
	return input
}

func (e *Engine) planFallbackRoute(ctx context.Context, input RouteInput) (RoutePlan, error) {
	policy := provider.RoutingPolicy{}
	var primary *provider.FallbackEntry
	fallbackEntries := e.registry.FallbackList
	if input.resolvedProfile != nil {
		profile := input.resolvedProfile
		policy = profile.policy
		fallbackEntries = policy.FallbackList
		if strings.TrimSpace(profile.profile.Provider) != "" || strings.TrimSpace(profile.profile.Model) != "" {
			primary = &provider.FallbackEntry{
				Provider: strings.TrimSpace(profile.profile.Provider),
				Model:    strings.TrimSpace(profile.profile.Model),
			}
		}
	} else if input.Profile != nil {
		resolved, err := resolveEffectiveProfile(e.registry, *input.Profile)
		if err != nil {
			return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, "engine.route.profile", err)
		}
		policy = resolved.policy
		fallbackEntries = policy.FallbackList
		if strings.TrimSpace(resolved.profile.Provider) != "" || strings.TrimSpace(resolved.profile.Model) != "" {
			primary = &provider.FallbackEntry{
				Provider: strings.TrimSpace(resolved.profile.Provider),
				Model:    strings.TrimSpace(resolved.profile.Model),
			}
		}
	}
	if len(fallbackEntries) == 0 && primary == nil {
		err := &NoEligibleModelError{Excludes: append([]string(nil), input.Excludes...), Cause: errors.New("fallbackList is empty")}
		return RoutePlan{}, review.WrapError(review.ClassUnavailable, "engine.route", err)
	}
	excludes := normalizeExcludes(input.Excludes)
	seen := make(map[string]bool, len(excludes))
	for _, ex := range excludes {
		seen[ex] = true
	}
	rejections := make([]RouteRejection, 0)
	var lastErr error
	exhausted := false
	if primary != nil {
		primaryKey := routeKey(primary.Provider, primary.Model)
		if !seen[primaryKey] {
			sel, err := provider.ResolveProviderWithRouting(ctx, e.registry, provider.ResolveInput{
				ProfileProvider: primary.Provider,
				ProfileModel:    primary.Model,
				Check:           input.Check,
			}, e.discovery, policy)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return RoutePlan{}, wrapContextError("engine.route", ctxErr)
				}
				lastErr = err
				exhausted = true
			} else {
				selKey := routeKey(sel.Provider, sel.Model)
				if !seen[selKey] {
					route, planErr := e.planSelection(ctx, sel, input, false)
					if planErr == nil {
						return route, nil
					}
					if ctxErr := ctx.Err(); ctxErr != nil {
						return RoutePlan{}, wrapContextError("engine.route", ctxErr)
					}
					rejections = append(rejections, RouteRejection{
						Provider: sel.Provider,
						Harness:  sel.Harness,
						Model:    sel.Model,
						Reason:   safeText(errorText(planErr)),
					})
					seen[selKey] = true
					excludes = appendUniqueString(excludes, selKey)
				}
			}
		}
	}
	limit := len(fallbackEntries) + len(excludes) + 1
	for i := 0; i < limit && !exhausted; i++ {
		if err := ctx.Err(); err != nil {
			return RoutePlan{}, wrapContextError("engine.route", err)
		}
		sel, err := provider.NextProviderWithRouting(ctx, e.registry, excludes, e.discovery, input.Check, policy)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return RoutePlan{}, wrapContextError("engine.route", ctxErr)
			}
			lastErr = err
			break
		}
		key := routeKey(sel.Provider, sel.Model)
		if seen[key] {
			excludes = appendUniqueString(excludes, key)
			continue
		}
		route, err := e.planSelection(ctx, sel, input, false)
		if err == nil {
			return route, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return RoutePlan{}, wrapContextError("engine.route", ctxErr)
		}
		rejections = append(rejections, RouteRejection{
			Provider: sel.Provider,
			Harness:  sel.Harness,
			Model:    sel.Model,
			Reason:   safeText(errorText(err)),
		})
		seen[key] = true
		excludes = appendUniqueString(excludes, key)
	}
	cause := &NoEligibleModelError{
		Rejections: rejections,
		Excludes:   append([]string(nil), excludes...),
		Cause:      lastErr,
	}
	return RoutePlan{}, review.WrapError(review.ClassUnavailable, "engine.route", cause)
}

func (e *Engine) planSelection(ctx context.Context, sel provider.Selection, input RouteInput, verifyAuth bool) (RoutePlan, error) {
	const op = "engine.route"
	if err := ctx.Err(); err != nil {
		return RoutePlan{}, wrapContextError(op, err)
	}
	rp, err := e.registry.ValidateProvider(sel.Provider)
	if err != nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	sel.Provider = rp.Name
	sel.Harness = rp.HarnessName
	if strings.TrimSpace(sel.Model) == "" {
		sel.Model = rp.Provider.Model
	}
	if strings.TrimSpace(sel.Effort) == "" {
		sel.Effort = effectiveProviderEffort(rp.Provider)
	}
	if input.Profile != nil && strings.TrimSpace(input.Profile.Effort) != "" {
		sel.Effort = strings.TrimSpace(input.Profile.Effort)
	}
	if err := validateSelectionCompatibility(e.registry, rp, sel); err != nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if verifyAuth && input.RequireAuth {
		ok, reason := provider.CheckCandidateUsability(ctx, e.registry, rp.Name, sel.Model, e.discovery, input.Check)
		if err := ctx.Err(); err != nil {
			return RoutePlan{}, wrapContextError(op, err)
		}
		if !ok {
			return RoutePlan{}, review.WrapError(review.ClassUnavailable, op,
				fmt.Errorf("provider %q model %q is not usable: %s", rp.Name, sel.Model, safeText(reason)))
		}
	}
	backend, err := e.backendFor(rp, sel.Model)
	if err != nil || backend == nil {
		cause := err
		if cause == nil {
			cause = fmt.Errorf("no backend configured for provider %q (harness %q)", rp.Name, rp.HarnessName)
		}
		return RoutePlan{}, review.WrapError(review.ClassUnavailable, op, cause)
	}
	backendCaps := backend.Capabilities()
	if err := backendCaps.Validate(); err != nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("backend %q capabilities: %w", backend.ID(), err))
	}
	if !backendCaps.ReadOnly && !input.AllowWrite {
		return RoutePlan{}, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("backend %q is not read-only and auto-fix was not authorized", backend.ID()))
	}
	if input.AllowWrite && !policy.BackendFixCapable(backend.ID()) {
		return RoutePlan{}, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("backend %q is not fix-capable for auto-fix", backend.ID()))
	}
	providerCaps, err := e.registry.Capabilities(rp.Name)
	if err != nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, err)
	}
	if err := providerCaps.Validate(); err != nil {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("provider %q capabilities: %w", rp.Name, err))
	}
	effective := reconcileCapabilities(providerCaps, backendCaps, input.AllowWrite)
	model := review.Model{Provider: rp.Name, ID: sel.Model, Effort: sel.Effort}

	if e.modelCapabilities != nil {
		mc, err := e.modelCapabilities(ctx, sel, backend.ID())
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return RoutePlan{}, wrapContextError(op, ctxErr)
			}
			return RoutePlan{}, review.WrapError(review.ClassUnsupported, op, fmt.Errorf("model capabilities for %s/%s: %w", rp.Name, sel.Model, err))
		}
		if !mc.Known {
			// Unverified model capability must not receive images.
			effective.SupportedMediaTypes = nil
		} else {
			if err := mc.Capabilities.Validate(); err != nil {
				return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("model capabilities: %w", err))
			}
			effective = narrowModelCapabilities(effective, mc.Capabilities)
		}
	}
	if source, ok := backend.(ModelCapabilitySource); ok {
		mc, err := source.ModelCapabilities(model)
		if err != nil {
			return RoutePlan{}, review.WrapError(review.ClassUnsupported, op, fmt.Errorf("model capabilities for %s/%s: %w", rp.Name, sel.Model, err))
		}
		if err := mc.Validate(); err != nil {
			return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("model capabilities: %w", err))
		}
		effective = narrowModelCapabilities(effective, mc)
	}

	for _, media := range input.RequiredMedia {
		normalized := strings.ToLower(strings.TrimSpace(media))
		if normalized == "" {
			return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("attachment media type is required"))
		}
		if !containsFold(effective.SupportedMediaTypes, normalized) {
			return RoutePlan{}, review.WrapError(review.ClassUnsupported, op,
				fmt.Errorf("model %s/%s cannot receive attachment media type %q", rp.Name, sel.Model, normalized))
		}
	}
	if effective.MaxInputBytes > 0 && input.EstimatedInputBytes > effective.MaxInputBytes {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op,
			fmt.Errorf("review input (%d bytes) exceeds the %d-byte limit for %s/%s",
				input.EstimatedInputBytes, effective.MaxInputBytes, rp.Name, sel.Model))
	}
	if effective.ReadOnly == false && !input.AllowWrite {
		return RoutePlan{}, review.WrapError(review.ClassUnsupported, op,
			fmt.Errorf("effective capabilities for %s/%s are not read-only", rp.Name, sel.Model))
	}

	timeout := rp.Harness.TimeoutSeconds
	if effective.MaxTimeoutSeconds > 0 && (timeout <= 0 || effective.MaxTimeoutSeconds < timeout) {
		timeout = effective.MaxTimeoutSeconds
	}
	if timeout <= 0 {
		return RoutePlan{}, review.WrapError(review.ClassInvalidRequest, op, fmt.Errorf("provider %q has no positive timeout bound", rp.Name))
	}
	if input.Profile != nil && input.Profile.AttemptTimeoutSeconds > 0 && input.Profile.AttemptTimeoutSeconds < timeout {
		timeout = input.Profile.AttemptTimeoutSeconds
	}

	return RoutePlan{
		Selection:      sel,
		Resolved:       rp,
		Backend:        backend,
		BackendID:      safeBackendID(backend, rp),
		Model:          model,
		Capabilities:   effective,
		TimeoutSeconds: timeout,
	}, nil
}

func validateSelectionCompatibility(reg *provider.Registry, rp provider.ResolvedProvider, sel provider.Selection) error {
	if reg == nil {
		return errors.New("registry is nil")
	}
	model := strings.TrimSpace(sel.Model)
	if model == "" || len(model) > 512 || strings.ContainsAny(model, " \t\r\n\x00") {
		return fmt.Errorf("model %q is invalid", sel.Model)
	}
	if slash := strings.IndexByte(model, '/'); slash > 0 {
		namespace := strings.ToLower(strings.TrimSpace(model[:slash]))
		if canonical, err := reg.ResolveProviderName(namespace); err == nil && canonical != rp.Name {
			return fmt.Errorf("model %q belongs to provider %q, not %q", model, canonical, rp.Name)
		}
	}
	if strings.TrimSpace(sel.Effort) == "" {
		return errors.New("effort is required")
	}
	return nil
}

func reconcileCapabilities(providerCaps, backendCaps review.Capabilities, allowWrite bool) review.Capabilities {
	return review.Capabilities{
		ReadOnly:            providerCaps.ReadOnly && backendCaps.ReadOnly && !allowWrite,
		NetworkAccess:       providerCaps.NetworkAccess && backendCaps.NetworkAccess,
		MaxInputBytes:       minPositiveInt64(providerCaps.MaxInputBytes, backendCaps.MaxInputBytes),
		MaxTimeoutSeconds:   minPositiveInt(providerCaps.MaxTimeoutSeconds, backendCaps.MaxTimeoutSeconds),
		SupportedMediaTypes: intersectMedia(providerCaps.SupportedMediaTypes, backendCaps.SupportedMediaTypes),
	}
}

func narrowModelCapabilities(base, extra review.Capabilities) review.Capabilities {
	out := base
	out.MaxInputBytes = minPositiveInt64(out.MaxInputBytes, extra.MaxInputBytes)
	out.MaxTimeoutSeconds = minPositiveInt(out.MaxTimeoutSeconds, extra.MaxTimeoutSeconds)
	out.SupportedMediaTypes = intersectMedia(out.SupportedMediaTypes, extra.SupportedMediaTypes)
	return out
}

func minPositiveInt64(values ...int64) int64 {
	var out int64
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if out == 0 || value < out {
			out = value
		}
	}
	return out
}

func minPositiveInt(values ...int) int {
	var out int
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if out == 0 || value < out {
			out = value
		}
	}
	return out
}

func intersectMedia(a, b []string) []string {
	allowed := make(map[string]bool, len(b))
	for _, item := range b {
		normalized := strings.ToLower(strings.TrimSpace(item))
		if normalized != "" {
			allowed[normalized] = true
		}
	}
	out := make([]string, 0, len(a))
	seen := make(map[string]bool, len(a))
	for _, item := range a {
		normalized := strings.ToLower(strings.TrimSpace(item))
		if normalized == "" || !allowed[normalized] || seen[normalized] {
			continue
		}
		seen[normalized] = true
		out = append(out, normalized)
	}
	return out
}

func containsFold(values []string, target string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func effectiveProviderEffort(p provider.Provider) string {
	if strings.TrimSpace(p.Effort) == "" {
		return "default"
	}
	return strings.TrimSpace(p.Effort)
}

func routeKey(providerName, model string) string {
	return strings.ToLower(strings.TrimSpace(providerName)) + ":" + strings.TrimSpace(model)
}

func normalizeExcludes(excludes []string) []string {
	out := make([]string, 0, len(excludes))
	seen := make(map[string]bool, len(excludes))
	for _, value := range excludes {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func safeBackendID(backend review.Backend, rp provider.ResolvedProvider) string {
	if backend != nil {
		if id := strings.TrimSpace(backend.ID()); id != "" {
			return safeText(id)
		}
	}
	return rp.HarnessName
}

var failoverReasonPattern = regexp.MustCompile(`(?i)(quota|rate[ _-]?limit|too many requests|resource[ _-]?exhausted|insufficient[ _-]?(quota|balance|credit)|cooldown|unauthori[sz]ed|unauthenticated|authentication|invalid.{0,12}key|api[ _-]?key|not logged in|credentials?|forbidden|failover eligible|provider-failure|per-attempt timeout|timed out|timeout|\b(401|403|429)\b)`)

func defaultFailoverEligible(result review.ExecutionResult, err error) bool {
	if err != nil {
		class := review.ErrorClassOf(err)
		if errors.Is(err, context.Canceled) || class == review.ClassCanceled {
			return false
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrTimeout) || class == review.ClassTimeout {
			return true
		}
		switch class {
		case review.ClassInvalidRequest, review.ClassUnsupported, review.ClassIncomplete, review.ClassPublish:
			return false
		}
		var marker interface{ FailoverEligible() bool }
		if errors.As(err, &marker) && marker.FailoverEligible() {
			return true
		}
	}
	if result.Status == review.StatusCompleted {
		return false
	}
	text := result.Reason
	if err != nil {
		text += " " + err.Error()
	}
	if result.Reason != "" && strings.HasPrefix(result.Reason, "max-turns:") {
		return false
	}
	if text == "" {
		return false
	}
	return failoverReasonPattern.MatchString(text)
}

func isTimeoutFailure(result review.ExecutionResult, err error) bool {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, review.ErrTimeout) || review.ErrorClassOf(err) == review.ClassTimeout {
			return true
		}
	}
	return result.Status == review.StatusFailed && failoverReasonPattern.MatchString(result.Reason) &&
		strings.Contains(strings.ToLower(result.Reason), "timeout")
}

func wrapProviderSelectionError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return wrapContextError(op, err)
	}
	var noUsable *provider.NoUsableProviderError
	if errors.As(err, &noUsable) {
		cause := &NoEligibleModelError{Attempts: append([]provider.CandidateAttempt(nil), noUsable.Attempts...), Cause: err}
		return review.WrapError(review.ClassUnavailable, op, cause)
	}
	if review.ErrorClassOf(err) != review.ClassInternal {
		return review.WrapError(review.ErrorClassOf(err), op, err)
	}
	return review.WrapError(review.ClassInvalidRequest, op, err)
}

func wrapContextError(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	return review.WrapError(review.ClassCanceled, op, err)
}
