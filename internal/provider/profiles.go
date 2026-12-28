package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/rules"
)

const (
	// DefaultProfileMaxAttempts is the legacy failover ceiling applied when a
	// profile omits maxAttempts or sets it to zero.
	DefaultProfileMaxAttempts = 4
	// MaxProfileMaxAttempts bounds one profile's failover attempts.
	MaxProfileMaxAttempts = 10
	// MaxProfileAttemptTimeoutSeconds bounds an optional per-attempt timeout.
	MaxProfileAttemptTimeoutSeconds = 86400
	// MaxProfileTotalBudgetSeconds bounds an optional total review budget.
	MaxProfileTotalBudgetSeconds = 86400
	// MaxProfileFocusBytes bounds trusted inline profile focus text.
	MaxProfileFocusBytes = 8192
	// MaxProfileCriteriaBytes bounds trusted inline profile criteria text.
	MaxProfileCriteriaBytes = 16384
	// maxProfileNameBytes bounds a profile name key in configuration.
	maxProfileNameBytes = 128
	// maxProfileCriteriaArrayEntries and maxProfileCriteriaArrayEntryChars
	// bound the array form of criteria to the same limits as the JSON schema.
	maxProfileCriteriaArrayEntries    = 16
	maxProfileCriteriaArrayEntryChars = 1023
	// DefaultBlockingSeverity is the trusted default minimum severity that
	// forces a changes_requested verdict.
	DefaultBlockingSeverity = "high"
	// BlockingSeverityNone disables trusted severity escalation.
	BlockingSeverityNone = "none"
	// IncompleteReviewComment downgrades an incomplete review to comment.
	IncompleteReviewComment = "comment"
	// IncompleteReviewFail fails an incomplete review as an incomplete error.
	IncompleteReviewFail = "fail"
)

// ReviewProfile is one named, trusted review profile record. Profiles select a
// provider/model/effort, optional ordered fallback candidates, trusted focus
// and criteria text, inherited path-scoped review rules, and bounded attempt
// time limits. They never declare executable hooks, binaries, endpoints,
// credentials, or permission changes.
type ReviewProfile struct {
	Provider              string          `json:"provider,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Effort                string          `json:"effort,omitempty"`
	FallbackList          []FallbackEntry `json:"fallbackList,omitempty"`
	Focus                 string          `json:"focus,omitempty"`
	Criteria              string          `json:"criteria,omitempty"`
	PathRules             []rules.Rule    `json:"pathRules,omitempty"`
	MaxAttempts           int             `json:"maxAttempts,omitempty"`
	AttemptTimeoutSeconds int             `json:"attemptTimeoutSeconds,omitempty"`
	TotalBudgetSeconds    int             `json:"totalBudgetSeconds,omitempty"`
	BlockingSeverity      string          `json:"blockingSeverity,omitempty"`
	IncompleteReview      string          `json:"incompleteReview,omitempty"`
}

// UnmarshalJSON decodes a profile strictly. Criteria may be a string or an
// array of strings (joined with newlines) for compatibility with list-oriented
// configuration; every other field is an exact profile field.
func (p *ReviewProfile) UnmarshalJSON(data []byte) error {
	if p == nil {
		return fmt.Errorf("profile is nil")
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("profile must be a JSON object")
	}
	type profileFields struct {
		Provider              string          `json:"provider"`
		Model                 string          `json:"model"`
		Effort                string          `json:"effort"`
		FallbackList          []FallbackEntry `json:"fallbackList"`
		Focus                 string          `json:"focus"`
		Criteria              json.RawMessage `json:"criteria"`
		PathRules             []rules.Rule    `json:"pathRules"`
		MaxAttempts           int             `json:"maxAttempts"`
		AttemptTimeoutSeconds int             `json:"attemptTimeoutSeconds"`
		TotalBudgetSeconds    int             `json:"totalBudgetSeconds"`
		BlockingSeverity      string          `json:"blockingSeverity"`
		IncompleteReview      string          `json:"incompleteReview"`
	}
	var fields profileFields
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fields); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	criteria := ""
	rawCriteria := bytes.TrimSpace(fields.Criteria)
	if len(rawCriteria) > 0 && !bytes.Equal(rawCriteria, []byte("null")) {
		switch rawCriteria[0] {
		case '"':
			if err := json.Unmarshal(rawCriteria, &criteria); err != nil {
				return fmt.Errorf("criteria must be a string or list of strings")
			}
		case '[':
			var entries []string
			if err := json.Unmarshal(rawCriteria, &entries); err != nil {
				return fmt.Errorf("criteria must be a string or list of strings")
			}
			if len(entries) > maxProfileCriteriaArrayEntries {
				return fmt.Errorf("criteria must contain at most %d entries", maxProfileCriteriaArrayEntries)
			}
			for _, entry := range entries {
				if utf8.RuneCountInString(entry) > maxProfileCriteriaArrayEntryChars {
					return fmt.Errorf("criteria entries must be at most %d characters", maxProfileCriteriaArrayEntryChars)
				}
			}
			criteria = strings.Join(entries, "\n")
		default:
			return fmt.Errorf("criteria must be a string or list of strings")
		}
	}
	*p = ReviewProfile{
		Provider:              fields.Provider,
		Model:                 fields.Model,
		Effort:                fields.Effort,
		FallbackList:          fields.FallbackList,
		Focus:                 fields.Focus,
		Criteria:              criteria,
		PathRules:             rules.Clone(fields.PathRules),
		MaxAttempts:           fields.MaxAttempts,
		AttemptTimeoutSeconds: fields.AttemptTimeoutSeconds,
		TotalBudgetSeconds:    fields.TotalBudgetSeconds,
		BlockingSeverity:      fields.BlockingSeverity,
		IncompleteReview:      fields.IncompleteReview,
	}
	return nil
}

// Clone returns a defensive copy of p, preserving an explicitly supplied
// empty fallback list distinct from an omitted list.
func (p ReviewProfile) Clone() ReviewProfile {
	p.FallbackList = cloneFallbackEntries(p.FallbackList)
	p.PathRules = rules.Clone(p.PathRules)
	return p
}

func cloneReviewProfile(p ReviewProfile) ReviewProfile {
	return p.Clone()
}

// ResolvedProfile is a validated, canonicalized ReviewProfile. Provider names
// and fallback providers are canonical (aliases resolved), the model is
// validated, and the effective fallback list is copied so callers cannot
// mutate the embedded Registry.
type ResolvedProfile struct {
	Provider              string          `json:"provider,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Effort                string          `json:"effort,omitempty"`
	FallbackList          []FallbackEntry `json:"fallbackList"`
	FallbackExplicit      bool            `json:"fallbackExplicit,omitempty"`
	Focus                 string          `json:"focus,omitempty"`
	Criteria              string          `json:"criteria,omitempty"`
	PathRules             []rules.Rule    `json:"pathRules,omitempty"`
	MaxAttempts           int             `json:"maxAttempts,omitempty"`
	AttemptTimeoutSeconds int             `json:"attemptTimeoutSeconds,omitempty"`
	TotalBudgetSeconds    int             `json:"totalBudgetSeconds,omitempty"`
	BlockingSeverity      string          `json:"blockingSeverity,omitempty"`
	IncompleteReview      string          `json:"incompleteReview,omitempty"`
}

// Clone returns a defensive copy of p.
func (p ResolvedProfile) Clone() ResolvedProfile {
	p.FallbackList = cloneFallbackEntries(p.FallbackList)
	p.PathRules = rules.Clone(p.PathRules)
	return p
}

func cloneResolvedProfile(p ResolvedProfile) ResolvedProfile {
	return p.Clone()
}

func cloneFallbackEntries(entries []FallbackEntry) []FallbackEntry {
	if entries == nil {
		return nil
	}
	out := make([]FallbackEntry, len(entries))
	copy(out, entries)
	return out
}

func validProfileName(name string) bool {
	return len(name) > 0 && len(name) <= maxProfileNameBytes && tokenRE.MatchString(name)
}

// SelectedProfile returns the validated selected profile and true when the
// configuration selects one. It returns a defensive copy.
func (c *Config) SelectedProfile() (ResolvedProfile, bool, error) {
	if c == nil || c.Registry == nil {
		return ResolvedProfile{}, false, fmt.Errorf("config registry is nil")
	}
	name := strings.TrimSpace(c.Settings.Profile)
	if name == "" {
		return ResolvedProfile{}, false, nil
	}
	profile, err := c.resolveProfileSelection(name)
	if err != nil {
		return ResolvedProfile{}, false, err
	}
	if profile == nil {
		return ResolvedProfile{}, false, nil
	}
	if err := validateEffectiveProfilePathRules(c.PathRules, *profile); err != nil {
		return ResolvedProfile{}, false, fmt.Errorf("selected profile %q: pathRules: %w", name, err)
	}
	return profile.Clone(), true, nil
}

func (c *Config) resolveProfileSelection(name string) (*ResolvedProfile, error) {
	if c == nil || c.Registry == nil {
		return nil, fmt.Errorf("config registry is nil")
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = strings.TrimSpace(c.Settings.Profile)
	}
	if trimmed == "" {
		return nil, nil
	}
	if resolved, ok := c.ResolvedProfiles[trimmed]; ok {
		cloned := resolved.Clone()
		return &cloned, nil
	}
	raw, ok := c.Profiles[trimmed]
	if !ok {
		return nil, fmt.Errorf("selected profile %q is not defined", trimmed)
	}
	resolved, err := ResolveProfile(c.Registry, raw)
	if err != nil {
		return nil, err
	}
	return &resolved, nil
}

// ActiveProfile returns the selected validated profile with the effective
// merged effort, or nil when no profile is selected. It returns a defensive
// copy suitable for engine routing and prompt wiring.
func (c *Config) ActiveProfile() (*ResolvedProfile, error) {
	resolved, ok, err := c.SelectedProfile()
	if err != nil || !ok {
		return nil, err
	}
	resolved = resolved.Clone()
	if effort := strings.TrimSpace(c.Settings.Effort); effort != "" {
		resolved.Effort = effort
	}
	return &resolved, nil
}

// RepoOverride returns provider/model selections set by top-level config or
// CLI fields rather than the selected profile's primary candidate. It returns
// empty strings when the profile supplies the primary selection.
func (c *Config) RepoOverride() (string, string) {
	if c == nil {
		return "", ""
	}
	if c.providerFromProfile {
		return "", ""
	}
	return strings.TrimSpace(c.Settings.Provider), strings.TrimSpace(c.Settings.Model)
}

// ResolveProfile validates and canonicalizes one ReviewProfile against reg.
// It is pure and returns a defensive copy; the Registry is never mutated.
func ResolveProfile(reg *Registry, profile ReviewProfile) (ResolvedProfile, error) {
	if reg == nil {
		return ResolvedProfile{}, fmt.Errorf("registry is nil")
	}
	trimmedProvider := strings.TrimSpace(profile.Provider)
	trimmedModel := strings.TrimSpace(profile.Model)
	trimmedEffort := strings.TrimSpace(profile.Effort)
	if trimmedEffort != "" && !effortRE.MatchString(trimmedEffort) {
		return ResolvedProfile{}, fmt.Errorf("selected effort is invalid")
	}
	if utf8.RuneCountInString(profile.Focus) > MaxProfileFocusBytes || strings.ContainsRune(profile.Focus, '\x00') {
		return ResolvedProfile{}, fmt.Errorf("profile focus is too long or invalid")
	}
	if utf8.RuneCountInString(profile.Criteria) > MaxProfileCriteriaBytes || strings.ContainsRune(profile.Criteria, '\x00') {
		return ResolvedProfile{}, fmt.Errorf("profile criteria is too long or invalid")
	}
	if err := rules.ValidateList(profile.PathRules); err != nil {
		return ResolvedProfile{}, err
	}
	maxAttempts := profile.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = DefaultProfileMaxAttempts
	}
	if maxAttempts < 1 || maxAttempts > MaxProfileMaxAttempts {
		return ResolvedProfile{}, fmt.Errorf("profile maxAttempts must be between 1 and %d", MaxProfileMaxAttempts)
	}
	attemptTimeout := profile.AttemptTimeoutSeconds
	if attemptTimeout < 0 || attemptTimeout > MaxProfileAttemptTimeoutSeconds {
		return ResolvedProfile{}, fmt.Errorf("profile attemptTimeoutSeconds must be between 0 and %d", MaxProfileAttemptTimeoutSeconds)
	}
	totalBudget := profile.TotalBudgetSeconds
	if totalBudget < 0 || totalBudget > MaxProfileTotalBudgetSeconds {
		return ResolvedProfile{}, fmt.Errorf("profile totalBudgetSeconds must be between 0 and %d", MaxProfileTotalBudgetSeconds)
	}
	blockingSeverity := strings.ToLower(strings.TrimSpace(profile.BlockingSeverity))
	if blockingSeverity == "" {
		blockingSeverity = DefaultBlockingSeverity
	}
	switch blockingSeverity {
	case BlockingSeverityNone, "low", "medium", "high", "critical":
	default:
		return ResolvedProfile{}, fmt.Errorf("profile blockingSeverity must be none, low, medium, high, or critical")
	}
	incompleteReview := strings.ToLower(strings.TrimSpace(profile.IncompleteReview))
	if incompleteReview == "" {
		incompleteReview = IncompleteReviewComment
	}
	switch incompleteReview {
	case IncompleteReviewComment, IncompleteReviewFail:
	default:
		return ResolvedProfile{}, fmt.Errorf("profile incompleteReview must be comment or fail")
	}

	var providerName, model string
	if trimmedProvider != "" {
		rp, err := reg.ValidateProvider(trimmedProvider)
		if err != nil {
			return ResolvedProfile{}, err
		}
		providerName = rp.Name
		model = trimmedModel
		if model == "" {
			model = rp.Provider.Model
		}
	} else if trimmedModel != "" {
		model = trimmedModel
		inferred := reg.InferProviderForModel(model)
		if strings.TrimSpace(inferred) != "" {
			rp, err := reg.ValidateProvider(inferred)
			if err != nil {
				return ResolvedProfile{}, err
			}
			providerName = rp.Name
		}
	}
	if model != "" {
		if err := validateModelName(model); err != nil {
			return ResolvedProfile{}, fmt.Errorf("selected model: %w", err)
		}
	}

	fallbackExplicit := profile.FallbackList != nil
	fallback := make([]FallbackEntry, 0)
	if fallbackExplicit {
		for i, entry := range profile.FallbackList {
			canonical, normalized, err := validateProfileFallbackEntry(reg, entry)
			if err != nil {
				return ResolvedProfile{}, fmt.Errorf("fallbackList[%d]: %w", i, err)
			}
			fallback = append(fallback, FallbackEntry{Provider: canonical, Model: normalized})
		}
	} else {
		for i, entry := range reg.FallbackList {
			canonical, normalized, err := validateProfileFallbackEntry(reg, entry)
			if err != nil {
				return ResolvedProfile{}, fmt.Errorf("default fallbackList[%d]: %w", i, err)
			}
			fallback = append(fallback, FallbackEntry{Provider: canonical, Model: normalized})
		}
	}

	return ResolvedProfile{
		Provider:              providerName,
		Model:                 model,
		Effort:                trimmedEffort,
		FallbackList:          cloneFallbackEntries(fallback),
		FallbackExplicit:      fallbackExplicit,
		Focus:                 profile.Focus,
		Criteria:              profile.Criteria,
		PathRules:             rules.Clone(profile.PathRules),
		MaxAttempts:           maxAttempts,
		AttemptTimeoutSeconds: attemptTimeout,
		TotalBudgetSeconds:    totalBudget,
		BlockingSeverity:      blockingSeverity,
		IncompleteReview:      incompleteReview,
	}, nil
}

func validateProfileFallbackEntry(reg *Registry, entry FallbackEntry) (string, string, error) {
	if reg == nil {
		return "", "", fmt.Errorf("registry is nil")
	}
	rawProvider := strings.TrimSpace(entry.Provider)
	if rawProvider == "" {
		return "", "", fmt.Errorf("provider is required")
	}
	rp, err := reg.ValidateProvider(rawProvider)
	if err != nil {
		return "", "", err
	}
	if rp.Provider.ManualOnly {
		return "", "", fmt.Errorf("manual-only provider %q cannot be in fallbackList", rp.Name)
	}
	model := strings.TrimSpace(entry.Model)
	if err := validateModelName(model); err != nil {
		return "", "", fmt.Errorf("model: %w", err)
	}
	return rp.Name, model, nil
}
