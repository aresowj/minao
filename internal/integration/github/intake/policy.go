package intake

import (
	"fmt"
	"sort"
	"strings"

	"github.com/aresowj/minao/internal/provider"
)

const genericReviewLabel = "ai-review"

// isGateReviewLabel reports whether a PR label is one the gate accepts as an
// automatic review trigger. Review label mappings outside this eligibility set
// are rejected so configuration cannot add custom label triggers.
func isGateReviewLabel(label string) bool {
	return label == genericReviewLabel || strings.HasPrefix(label, genericReviewLabel+":")
}

// fixedGateCommentAssociations is the single source for comment trigger
// eligibility shared by the workflow gate and TriggerPolicy. Custom or
// injected registries cannot narrow or otherwise alter this set.
var fixedGateCommentAssociations = []string{"OWNER", "MEMBER", "COLLABORATOR"}

var gateCommentAssociations = map[string]bool{
	"OWNER":        true,
	"MEMBER":       true,
	"COLLABORATOR": true,
}

// TriggerPolicy is an immutable snapshot of trusted GitHub trigger routing:
// the resolved provider catalog, default selection, aliases, review label
// mappings, and allowed comment associations. It is built only from trusted
// configuration and is never derived from untrusted PR content or the
// reviewed checkout.
type TriggerPolicy struct {
	providers           map[string]string // normalized canonical name or alias -> canonical provider
	providerNames       []string          // sorted canonical provider names
	defaultProvider     string
	reviewLabels        map[string]string // label -> canonical provider
	allowedAssociations []string
	allowedAssociation  map[string]bool
}

// NewTriggerPolicy builds an immutable trigger policy from a trusted,
// validated provider registry. Aliases and label targets are canonicalized.
func NewTriggerPolicy(reg *provider.Registry) (TriggerPolicy, error) {
	if reg == nil {
		return TriggerPolicy{}, fmt.Errorf("trigger policy: registry is nil")
	}
	if err := reg.Validate(); err != nil {
		return TriggerPolicy{}, fmt.Errorf("trigger policy: %w", err)
	}
	providers := make(map[string]string, len(reg.Providers)+len(reg.Aliases))
	names := make([]string, 0, len(reg.Providers))
	for name := range reg.Providers {
		canonical, err := reg.ResolveProviderName(name)
		if err != nil {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: %w", err)
		}
		names = append(names, canonical)
		providers[strings.ToLower(strings.TrimSpace(name))] = canonical
	}
	sort.Strings(names)
	for alias := range reg.Aliases {
		canonical, err := reg.ResolveProviderName(alias)
		if err != nil {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: alias %q: %w", alias, err)
		}
		providers[strings.ToLower(strings.TrimSpace(alias))] = canonical
	}
	defaultProvider, err := reg.ResolveProviderName(reg.DefaultProvider)
	if err != nil {
		return TriggerPolicy{}, fmt.Errorf("trigger policy: default provider: %w", err)
	}
	if reg.Providers[defaultProvider].ManualOnly {
		return TriggerPolicy{}, fmt.Errorf("trigger policy: manual-only provider %q cannot be the default", defaultProvider)
	}
	reviewLabels := make(map[string]string, len(reg.ReviewLabels))
	for label, name := range reg.ReviewLabels {
		if strings.TrimSpace(label) == "" {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: invalid review label %q", label)
		}
		if !isGateReviewLabel(label) {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: review label %q must be %q or start with %q",
				label, genericReviewLabel, genericReviewLabel+":")
		}
		canonical, err := reg.ResolveProviderName(name)
		if err != nil {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: review label %q: %w", label, err)
		}
		if label == genericReviewLabel {
			// The generic label always means default routing; ignore any
			// compatibility mapping for it.
			continue
		}
		reviewLabels[label] = canonical
	}
	allowedSet := make(map[string]bool, len(fixedGateCommentAssociations))
	for _, association := range reg.AllowedCommentAssociations {
		if strings.TrimSpace(association) == "" {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: empty allowed comment association")
		}
		if !gateCommentAssociations[association] {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: unsupported comment association %q", association)
		}
		allowedSet[association] = true
	}
	for _, association := range fixedGateCommentAssociations {
		if !allowedSet[association] {
			return TriggerPolicy{}, fmt.Errorf("trigger policy: allowedCommentAssociations must be the fixed gate associations %s",
				strings.Join(fixedGateCommentAssociations, ", "))
		}
	}
	allowed := append([]string(nil), fixedGateCommentAssociations...)
	return TriggerPolicy{
		providers:           providers,
		providerNames:       names,
		defaultProvider:     defaultProvider,
		reviewLabels:        reviewLabels,
		allowedAssociations: allowed,
		allowedAssociation:  allowedSet,
	}, nil
}

// DefaultTriggerPolicy builds a trigger policy from the embedded default
// provider registry.
func DefaultTriggerPolicy() (TriggerPolicy, error) {
	reg, err := provider.DefaultRegistry()
	if err != nil {
		return TriggerPolicy{}, fmt.Errorf("default trigger policy: %w", err)
	}
	return NewTriggerPolicy(reg)
}

// DefaultProvider returns the canonical default provider name.
func (p TriggerPolicy) DefaultProvider() string {
	return p.defaultProvider
}

// Providers returns the sorted canonical provider names accepted by this
// policy. Aliases are not listed separately.
func (p TriggerPolicy) Providers() []string {
	return append([]string(nil), p.providerNames...)
}

// ResolveProvider canonicalizes an explicitly named provider or alias.
func (p TriggerPolicy) ResolveProvider(name string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if normalized == "" {
		return "", false
	}
	canonical, ok := p.providers[normalized]
	return canonical, ok
}

// SupportsProvider reports whether an explicitly named provider or alias is
// accepted by this policy.
func (p TriggerPolicy) SupportsProvider(name string) bool {
	_, ok := p.ResolveProvider(name)
	return ok
}

// ProviderForReviewLabel maps a trusted PR label to its canonical provider.
// The generic "ai-review" label returns an empty provider with ok true,
// meaning the repository/default provider should be used.
func (p TriggerPolicy) ProviderForReviewLabel(label string) (provider string, ok bool) {
	if label == genericReviewLabel {
		return "", true
	}
	provider, ok = p.reviewLabels[label]
	return provider, ok
}

// ReviewLabels returns a copy of the label-to-provider mapping.
func (p TriggerPolicy) ReviewLabels() map[string]string {
	out := make(map[string]string, len(p.reviewLabels))
	for label, name := range p.reviewLabels {
		out[label] = name
	}
	return out
}

// AllowedCommentAssociations returns the author associations authorized to
// select a provider in /review comments.
func (p TriggerPolicy) AllowedCommentAssociations() []string {
	return append([]string(nil), p.allowedAssociations...)
}

// AllowsCommentAssociation reports whether association may trigger a review.
func (p TriggerPolicy) AllowsCommentAssociation(association string) bool {
	return p.allowedAssociation[association]
}

func (p TriggerPolicy) unsupportedProviderError(name string) error {
	normalized := strings.ToLower(strings.TrimSpace(name))
	return fmt.Errorf("%w '%s'. Supported providers: %s",
		ErrUnsupportedProvider, normalized, strings.Join(p.providerNames, ", "))
}

func (p TriggerPolicy) withDefaultProvider(name string) (TriggerPolicy, error) {
	canonical, ok := p.ResolveProvider(name)
	if !ok {
		return TriggerPolicy{}, p.unsupportedProviderError(name)
	}
	next := p
	next.defaultProvider = canonical
	return next, nil
}

func legacyDefaultTriggerPolicy() (TriggerPolicy, error) {
	return DefaultTriggerPolicy()
}

// SupportedProviders returns the provider identifiers accepted from trusted
// trigger configuration for the legacy default policy. The returned slice is
// a copy.
func SupportedProviders() []string {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return nil
	}
	return policy.Providers()
}

// IsSupportedProvider reports whether provider names an allowed provider
// under the legacy default trigger policy.
func IsSupportedProvider(provider string) bool {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return false
	}
	return policy.SupportsProvider(provider)
}

// ReviewLabelProviders returns a copy of the legacy default label map.
func ReviewLabelProviders() map[string]string {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return nil
	}
	return policy.ReviewLabels()
}

// ProviderForReviewLabel maps a trusted PR label to its provider under the
// legacy default trigger policy.
func ProviderForReviewLabel(label string) (provider string, ok bool) {
	policy, err := legacyDefaultTriggerPolicy()
	if err != nil {
		return "", false
	}
	return policy.ProviderForReviewLabel(label)
}
