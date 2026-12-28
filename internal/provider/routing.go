package provider

import (
	"context"
	"fmt"
	"strings"
)

// RoutingPolicy is a validated, instance-owned candidate walk policy. It is
// detached from the embedded Registry so engine callers can route with a
// selected profile's fallback list and bounds without mutating registry data
// or widening Registry.Validate's legacy fallback invariants.
type RoutingPolicy struct {
	FallbackList          []FallbackEntry `json:"fallbackList"`
	MaxAttempts           int             `json:"maxAttempts,omitempty"`
	AttemptTimeoutSeconds int             `json:"attemptTimeoutSeconds,omitempty"`
	TotalBudgetSeconds    int             `json:"totalBudgetSeconds,omitempty"`
}

// Clone returns a defensive copy of p.
func (p RoutingPolicy) Clone() RoutingPolicy {
	p.FallbackList = cloneFallbackEntries(p.FallbackList)
	return p
}

// Validate checks p against r. A nil fallback list means the legacy embedded
// fallback list; a non-nil empty list means no automatic fallback.
func (p RoutingPolicy) Validate(r *Registry) error {
	_, err := normalizeRoutingPolicy(r, p)
	return err
}

// ResolveRouting resolves a validated RoutingPolicy from either a ReviewProfile
// or a ResolvedProfile. It returns a defensive copy and never mutates r.
func ResolveRouting(r *Registry, profile any) (RoutingPolicy, error) {
	var raw ReviewProfile
	switch value := profile.(type) {
	case ReviewProfile:
		raw = value
	case *ReviewProfile:
		if value == nil {
			return RoutingPolicy{}, fmt.Errorf("profile is nil")
		}
		raw = *value
	case ResolvedProfile:
		raw = reviewProfileFromResolved(value)
	case *ResolvedProfile:
		if value == nil {
			return RoutingPolicy{}, fmt.Errorf("profile is nil")
		}
		raw = reviewProfileFromResolved(*value)
	default:
		return RoutingPolicy{}, fmt.Errorf("unsupported profile type %T", profile)
	}
	resolved, err := ResolveProfile(r, raw)
	if err != nil {
		return RoutingPolicy{}, err
	}
	return RoutingPolicy{
		FallbackList:          cloneFallbackEntries(resolved.FallbackList),
		MaxAttempts:           resolved.MaxAttempts,
		AttemptTimeoutSeconds: resolved.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    resolved.TotalBudgetSeconds,
	}, nil
}

func reviewProfileFromResolved(resolved ResolvedProfile) ReviewProfile {
	return ReviewProfile{
		Provider:              resolved.Provider,
		Model:                 resolved.Model,
		Effort:                resolved.Effort,
		FallbackList:          cloneFallbackEntries(resolved.FallbackList),
		Focus:                 resolved.Focus,
		Criteria:              resolved.Criteria,
		VerifyFindings:        cloneBoolPointer(resolved.VerifyFindings),
		MaxAttempts:           resolved.MaxAttempts,
		AttemptTimeoutSeconds: resolved.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    resolved.TotalBudgetSeconds,
		BlockingSeverity:      resolved.BlockingSeverity,
		IncompleteReview:      resolved.IncompleteReview,
	}
}

func normalizeRoutingPolicy(r *Registry, policy RoutingPolicy) (RoutingPolicy, error) {
	if r == nil {
		return RoutingPolicy{}, fmt.Errorf("registry is nil")
	}
	resolved, err := ResolveProfile(r, ReviewProfile{
		FallbackList:          policy.FallbackList,
		MaxAttempts:           policy.MaxAttempts,
		AttemptTimeoutSeconds: policy.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    policy.TotalBudgetSeconds,
	})
	if err != nil {
		return RoutingPolicy{}, err
	}
	return RoutingPolicy{
		FallbackList:          cloneFallbackEntries(resolved.FallbackList),
		MaxAttempts:           resolved.MaxAttempts,
		AttemptTimeoutSeconds: resolved.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    resolved.TotalBudgetSeconds,
	}, nil
}

// ResolveProviderWithRouting is ResolveProvider with an explicit validated
// routing policy for fallback selection. Explicit and repository selections
// never fall back and behave exactly like ResolveProvider.
func ResolveProviderWithRouting(ctx context.Context, r *Registry, input ResolveInput, discovery Discovery, policy RoutingPolicy) (Selection, error) {
	if r == nil {
		return Selection{}, fmt.Errorf("registry is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	normalized, err := normalizeRoutingPolicy(r, policy)
	if err != nil {
		return Selection{}, err
	}
	if strings.TrimSpace(input.ExplicitProvider) != "" || strings.TrimSpace(input.ExplicitModel) != "" ||
		strings.TrimSpace(input.RepoProvider) != "" || strings.TrimSpace(input.RepoModel) != "" {
		return ResolveProvider(ctx, r, input, discovery)
	}
	if strings.TrimSpace(input.ProfileProvider) != "" || strings.TrimSpace(input.ProfileModel) != "" {
		return resolveProfilePrimary(ctx, r, input.ProfileProvider, input.ProfileModel, normalized.FallbackList, input.Check, discovery)
	}
	return resolveFallbackEntries(ctx, r, normalized.FallbackList, input.Check, discovery)
}

// ResolveProviderWithPolicy is an alias for ResolveProviderWithRouting.
func ResolveProviderWithPolicy(ctx context.Context, r *Registry, input ResolveInput, discovery Discovery, policy RoutingPolicy) (Selection, error) {
	return ResolveProviderWithRouting(ctx, r, input, discovery, policy)
}

func resolveProfilePrimary(ctx context.Context, r *Registry, providerName, model string, fallback []FallbackEntry, opts CheckOptions, discovery Discovery) (Selection, error) {
	attempts := make([]CandidateAttempt, 0, len(fallback)+1)
	primary := validateAndCheckCandidate(ctx, r, providerName, model, discovery, opts)
	attempts = append(attempts, primary)
	if primary.OK {
		rp, err := r.ValidateProvider(primary.Provider)
		if err != nil {
			return Selection{}, err
		}
		return Selection{
			Provider:     rp.Name,
			Harness:      rp.HarnessName,
			Model:        primary.Model,
			Effort:       effectiveEffort(rp.Provider),
			Source:       "profile",
			FallbackUsed: false,
			Attempts:     attempts,
		}, nil
	}
	for _, entry := range fallback {
		if err := ctx.Err(); err != nil {
			return Selection{}, err
		}
		attempt := validateAndCheckCandidate(ctx, r, entry.Provider, entry.Model, discovery, opts)
		attempts = append(attempts, attempt)
		if !attempt.OK {
			continue
		}
		rp, err := r.ValidateProvider(attempt.Provider)
		if err != nil {
			return Selection{}, err
		}
		return Selection{
			Provider:     rp.Name,
			Harness:      rp.HarnessName,
			Model:        attempt.Model,
			Effort:       effectiveEffort(rp.Provider),
			Source:       "fallback",
			FallbackUsed: true,
			Attempts:     attempts,
		}, nil
	}
	return Selection{}, &NoUsableProviderError{Attempts: attempts}
}

func resolveFallbackEntries(ctx context.Context, r *Registry, entries []FallbackEntry, opts CheckOptions, discovery Discovery) (Selection, error) {
	if len(entries) == 0 {
		return Selection{}, fmt.Errorf("No provider/model specified and fallbackList is empty.")
	}
	attempts := make([]CandidateAttempt, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return Selection{}, err
		}
		attempt := validateAndCheckCandidate(ctx, r, entry.Provider, entry.Model, discovery, opts)
		attempts = append(attempts, attempt)
		if !attempt.OK {
			continue
		}
		rp, err := r.ValidateProvider(attempt.Provider)
		if err != nil {
			return Selection{}, err
		}
		return Selection{
			Provider:     rp.Name,
			Harness:      rp.HarnessName,
			Model:        attempt.Model,
			Effort:       effectiveEffort(rp.Provider),
			Source:       "fallback",
			FallbackUsed: true,
			Attempts:     attempts,
		}, nil
	}
	return Selection{}, &NoUsableProviderError{Attempts: attempts}
}

// NextProviderWithRouting returns the first usable policy fallback candidate
// not excluded by "<provider>:<model>". A nil policy fallback list keeps the
// legacy embedded fallback list; an explicit empty list has no candidates.
func NextProviderWithRouting(ctx context.Context, r *Registry, excludes []string, discovery Discovery, opts CheckOptions, policy RoutingPolicy) (Selection, error) {
	if r == nil {
		return Selection{}, fmt.Errorf("registry is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	normalized, err := normalizeRoutingPolicy(r, policy)
	if err != nil {
		return Selection{}, err
	}
	excluded := make(map[string]bool, len(excludes))
	for _, value := range excludes {
		excluded[strings.TrimSpace(value)] = true
	}
	for _, entry := range normalized.FallbackList {
		if err := ctx.Err(); err != nil {
			return Selection{}, err
		}
		key := entry.Provider + ":" + entry.Model
		if excluded[key] {
			continue
		}
		attempt := validateAndCheckCandidate(ctx, r, entry.Provider, entry.Model, discovery, opts)
		if !attempt.OK {
			continue
		}
		rp, err := r.ValidateProvider(attempt.Provider)
		if err != nil {
			continue
		}
		return Selection{
			Provider:     rp.Name,
			Harness:      rp.HarnessName,
			Model:        attempt.Model,
			Effort:       effectiveEffort(rp.Provider),
			Source:       "fallback",
			FallbackUsed: true,
			Attempts:     []CandidateAttempt{attempt},
		}, nil
	}
	return Selection{}, fmt.Errorf("no usable fallback provider remains")
}

// NextProviderWithPolicy is an alias for NextProviderWithRouting.
func NextProviderWithPolicy(ctx context.Context, r *Registry, excludes []string, discovery Discovery, opts CheckOptions, policy RoutingPolicy) (Selection, error) {
	return NextProviderWithRouting(ctx, r, excludes, discovery, opts, policy)
}

// RoutingPolicy returns the validated routing policy for the configuration's
// selected profile, or the legacy embedded fallback policy when no profile is
// selected.
func (c *Config) RoutingPolicy() (RoutingPolicy, error) {
	if c == nil || c.Registry == nil {
		return RoutingPolicy{}, fmt.Errorf("config registry is nil")
	}
	resolved, ok, err := c.SelectedProfile()
	if err != nil {
		return RoutingPolicy{}, err
	}
	if !ok {
		return ResolveRouting(c.Registry, ReviewProfile{})
	}
	return ResolveRouting(c.Registry, resolved)
}
