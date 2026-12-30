package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/input/privacy"
)

const (
	// ConfigVersion is the current schema version for Minao config.json files.
	ConfigVersion = 2
	// ConfigVersionV1 is the legacy config.json schema version, still accepted
	// with its original field semantics.
	ConfigVersionV1 = 1
	// maxConfigFileBytes bounds trusted configuration input.
	maxConfigFileBytes = 1 << 20
	// Review shell permission modes accepted in trusted configuration.
	ReviewShellReadOnly  = "read-only"
	ReviewShellAllowlist = "allowlist"
	ReviewShellFull      = "full"
	// Publication approval policy modes accepted in trusted configuration.
	PublicationApprovalAdvisory = "advisory"
	PublicationApprovalApprove  = "approve"
	// maxReviewAllowedCommands and maxReviewAllowedCommandChars bound the
	// trusted shell allowlist.
	maxReviewAllowedCommands     = 64
	maxReviewAllowedCommandChars = 256
)

// ReviewPermissions is the trusted shell policy for review runs. The zero
// value is strictly read-only. Untrusted repository configuration is ignored
// by Load and can never widen these permissions.
type ReviewPermissions struct {
	Shell           string   `json:"shell,omitempty"`
	AllowedCommands []string `json:"allowedCommands,omitempty"`
}

// Clone returns a defensive copy of p.
func (p ReviewPermissions) Clone() ReviewPermissions {
	out := p
	if p.AllowedCommands != nil {
		out.AllowedCommands = append([]string(nil), p.AllowedCommands...)
	}
	return out
}

func cloneReviewPermissions(p ReviewPermissions) ReviewPermissions {
	return p.Clone()
}

func permissionsSpecified(p ReviewPermissions) bool {
	return strings.TrimSpace(p.Shell) != "" || len(p.AllowedCommands) > 0
}

// NormalizeReviewPermissions trims and validates a trusted review shell
// permission record. Shell must be "", "read-only", "allowlist", or "full";
// an allowlist requires between 1 and 64 bounded command patterns and every
// other mode must not carry allowedCommands.
func NormalizeReviewPermissions(p ReviewPermissions) (ReviewPermissions, error) {
	shell := strings.TrimSpace(p.Shell)
	switch shell {
	case "", ReviewShellReadOnly, ReviewShellAllowlist, ReviewShellFull:
	default:
		return ReviewPermissions{}, fmt.Errorf("permissions.shell must be read-only, allowlist, or full")
	}
	if len(p.AllowedCommands) > maxReviewAllowedCommands {
		return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands must contain at most %d entries", maxReviewAllowedCommands)
	}
	var commands []string
	if len(p.AllowedCommands) > 0 {
		commands = make([]string, 0, len(p.AllowedCommands))
		for i, raw := range p.AllowedCommands {
			if containsReviewControlChar(raw) {
				return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands[%d] contains control characters", i)
			}
			command := strings.TrimSpace(raw)
			if command == "" {
				return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands[%d] must not be empty", i)
			}
			if utf8.RuneCountInString(command) > maxReviewAllowedCommandChars {
				return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands[%d] must be at most %d characters", i, maxReviewAllowedCommandChars)
			}
			if strings.ContainsAny(command, "():") {
				return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands[%d] must not contain '(', ')', or ':'", i)
			}
			if isWildcardOnlyCommand(command) {
				return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands[%d] must not be wildcard-only; use shell \"full\" for unrestricted shell", i)
			}
			commands = append(commands, command)
		}
	}
	switch shell {
	case ReviewShellAllowlist:
		if len(commands) == 0 {
			return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands must not be empty when shell is \"allowlist\"")
		}
	default:
		if len(commands) > 0 {
			return ReviewPermissions{}, fmt.Errorf("permissions.allowedCommands requires shell \"allowlist\"")
		}
		commands = nil
	}
	return ReviewPermissions{Shell: shell, AllowedCommands: commands}, nil
}

func isWildcardOnlyCommand(command string) bool {
	for _, r := range command {
		if r != '*' && r != ' ' && r != '\t' {
			return false
		}
	}
	return command != ""
}

func containsReviewControlChar(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// PublicationPolicy is the trusted operator policy for result publication. The
// zero value is advisory: pass verdicts publish as non-blocking comments and
// never retire earlier blockers. Explicit "approve" policy is required before
// Minao may submit APPROVE.
type PublicationPolicy struct {
	Approval string `json:"approval,omitempty"`
}

// NormalizePublicationPolicy trims and validates a trusted publication policy.
func NormalizePublicationPolicy(p PublicationPolicy) (PublicationPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(p.Approval)) {
	case "", PublicationApprovalAdvisory:
		return PublicationPolicy{Approval: PublicationApprovalAdvisory}, nil
	case PublicationApprovalApprove:
		return PublicationPolicy{Approval: PublicationApprovalApprove}, nil
	default:
		return PublicationPolicy{}, fmt.Errorf("publication.approval must be advisory or approve")
	}
}

func publicationSpecified(p PublicationPolicy) bool {
	return strings.TrimSpace(p.Approval) != ""
}

// Settings is the selection and model-options layer. It merges from personal
// config, project config, and explicit CLI settings.
type Settings struct {
	Provider     string            `json:"provider,omitempty"`
	Model        string            `json:"model,omitempty"`
	Effort       string            `json:"effort,omitempty"`
	Profile      string            `json:"profile,omitempty"`
	ModelOptions ModelOptions      `json:"modelOptions,omitempty"`
	Permissions  ReviewPermissions `json:"permissions,omitempty"`
}

// Config is the fully loaded registry and settings.
type Config struct {
	Registry            *Registry
	ProjectInstructions string `json:"-"`
	Settings            Settings
	// Exclusions are trusted narrowing path exclusions loaded from trusted
	// configuration and a trusted .minaoignore file. Untrusted repository files
	// are never interpreted as policy.
	Exclusions []string
	// IncludeUntracked overrides untracked-file inclusion for local --changes
	// when non-nil. Nil preserves the legacy default (include untracked files).
	IncludeUntracked *bool
	// Profiles holds merged named profile definitions by name. Higher
	// precedence layers replace a same-named profile as a whole record.
	Profiles map[string]ReviewProfile
	// ResolvedProfiles holds validated, canonicalized copies of Profiles.
	ResolvedProfiles map[string]ResolvedProfile
	Publication      PublicationPolicy
	Sources          []string

	// providerFromProfile tracks whether the final merged provider/model pair
	// was supplied by the selected profile rather than a top-level config or
	// CLI override.
	providerFromProfile bool
}

// InputExclusions returns a defensive copy of trusted exclusion patterns.
func (c Config) InputExclusions() []string {
	return append([]string(nil), c.Exclusions...)
}

// IncludeUntrackedEnabled reports whether local working-tree collection should
// include untracked files. The zero configuration preserves the legacy default.
func (c Config) IncludeUntrackedEnabled() bool {
	if c.IncludeUntracked == nil {
		return true
	}
	return *c.IncludeUntracked
}

// LoadOptions controls configuration discovery and trust.
type LoadOptions struct {
	// ProjectRoot is the checkout or directory under review. Its
	// .minao/config.json is ignored unless explicitly trusted locally.
	ProjectRoot string
	// TrustedRoot is a separate trusted checkout/config root, required in CI.
	TrustedRoot string
	// TrustProjectConfig grants explicit local trust to ProjectRoot's config.
	TrustProjectConfig bool
	// CI requires a separate TrustedRoot and never reads ProjectRoot config.
	CI bool
	// ConfigDir overrides os.UserConfigDir()/minao for personal files.
	ConfigDir string
	// Explicit holds CLI-level overrides with the highest precedence.
	Explicit Settings
}

type configDocument struct {
	Schema       string                   `json:"$schema,omitempty"`
	Version      int                      `json:"version,omitempty"`
	Provider     string                   `json:"provider,omitempty"`
	Model        string                   `json:"model,omitempty"`
	Effort       string                   `json:"effort,omitempty"`
	Profile      string                   `json:"profile,omitempty"`
	Profiles     map[string]ReviewProfile `json:"profiles,omitempty"`
	ModelOptions ModelOptions             `json:"modelOptions,omitempty"`
	Permissions  ReviewPermissions        `json:"permissions,omitempty"`
	Publication  PublicationPolicy        `json:"publication,omitempty"`
	// Exclusions are trusted narrowing path exclusions. IncludeUntracked
	// controls whether local working-tree collection adds untracked files.
	Exclusions       []string            `json:"exclusions,omitempty"`
	IncludeUntracked *bool               `json:"includeUntracked,omitempty"`
	Providers        map[string]Provider `json:"providers,omitempty"`
	Aliases          map[string]string   `json:"aliases,omitempty"`

	// permissionsSet records whether the document contained a permissions
	// key, including {} or {"shell":""}, so an explicit record can narrow a
	// lower-precedence policy to the read-only default.
	permissionsSet bool
	// publicationSet records whether the document contained a publication key,
	// including {} that resets a lower layer to advisory.
	publicationSet bool
}

type providerOverlay struct {
	Schema    string              `json:"$schema,omitempty"`
	Version   int                 `json:"version,omitempty"`
	Providers map[string]Provider `json:"providers,omitempty"`
	Aliases   map[string]string   `json:"aliases,omitempty"`
}

// Load merges configuration in descending precedence: explicit CLI settings,
// trusted project .minao/config.json, personal config.json and
// providers.json, then embedded defaults. Untrusted project configuration is
// ignored; CI requires TrustedRoot to be separate from ProjectRoot.
func Load(opts LoadOptions) (Config, error) {
	reg, err := DefaultRegistry()
	if err != nil {
		return Config{}, err
	}
	builtinProviders := make(map[string]bool, len(reg.Providers))
	for name := range reg.Providers {
		builtinProviders[name] = true
	}
	builtinAliases := make(map[string]bool, len(reg.Aliases))
	for name := range reg.Aliases {
		builtinAliases[name] = true
	}

	config := Config{Registry: reg, Sources: []string{"defaults"}}
	type configLayer struct {
		source string
		doc    *configDocument
	}
	var layers []configLayer

	loadConfigFile := func(path, source string) error {
		doc, ok, err := readConfigDocument(path)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := applyRegistryOverlay(reg, builtinProviders, builtinAliases, doc.Providers, doc.Aliases, source); err != nil {
			return err
		}
		layers = append(layers, configLayer{source: source, doc: doc})
		config.Sources = append(config.Sources, source)
		return nil
	}

	projectRoot, err := trustedProjectRoot(opts)
	if err != nil {
		return Config{}, err
	}
	if projectRoot != "" {
		config.ProjectInstructions, err = readProjectInstructions(projectRoot)
		if err != nil {
			return Config{}, fmt.Errorf("project instructions: %w", err)
		}
	}

	personalDir := opts.ConfigDir
	if personalDir == "" {
		if base, err := os.UserConfigDir(); err == nil && strings.TrimSpace(base) != "" {
			personalDir = filepath.Join(base, brand.ConfigDirName)
		}
	}
	if personalDir != "" {
		if err := loadConfigFile(filepath.Join(personalDir, brand.ConfigFileName), "personal/config.json"); err != nil {
			return Config{}, err
		}
		providersPath := filepath.Join(personalDir, PersonalProvidersFileName)
		overlay, ok, err := readProviderOverlay(providersPath)
		if err != nil {
			return Config{}, err
		}
		if ok {
			if err := applyRegistryOverlay(reg, builtinProviders, builtinAliases, overlay.Providers, overlay.Aliases, "personal/providers.json"); err != nil {
				return Config{}, err
			}
			config.Sources = append(config.Sources, "personal/providers.json")
		}
	}

	if projectRoot != "" {
		projectConfigPath := filepath.Join(projectRoot, ProjectConfigDir, brand.ConfigFileName)
		if err := loadConfigFile(projectConfigPath, "project/config.json"); err != nil {
			return Config{}, err
		}
	}

	if err := reg.Validate(); err != nil {
		return Config{}, err
	}

	var exclusions []string
	var includeUntracked *bool
	for _, layer := range layers {
		normalized, err := privacy.NormalizeExclusions(layer.doc.Exclusions)
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", layer.source, err)
		}
		exclusions = appendUniqueStrings(exclusions, normalized...)
		if layer.doc.IncludeUntracked != nil {
			value := *layer.doc.IncludeUntracked
			includeUntracked = &value
		}
	}
	if projectRoot != "" {
		patterns, err := readTrustedMinAignore(projectRoot)
		if err != nil {
			return Config{}, fmt.Errorf("trusted .minaoignore: %w", err)
		}
		exclusions = appendUniqueStrings(exclusions, patterns...)
	}
	normalizedExclusions, err := privacy.NormalizeExclusions(exclusions)
	if err != nil {
		return Config{}, fmt.Errorf("trusted exclusions: %w", err)
	}
	config.Exclusions = normalizedExclusions
	config.IncludeUntracked = includeUntracked

	// Profile definitions merge by name as whole records. A higher layer
	// replaces a same-named lower definition without field inheritance.
	mergedProfiles := make(map[string]ReviewProfile)
	for _, layer := range layers {
		for _, name := range sortedConfigKeys(layer.doc.Profiles) {
			if !validProfileName(name) {
				return Config{}, fmt.Errorf("%s: invalid profile name %q", layer.source, name)
			}
			mergedProfiles[name] = cloneReviewProfile(layer.doc.Profiles[name])
		}
	}
	var configProfiles map[string]ReviewProfile
	var resolvedProfiles map[string]ResolvedProfile
	if len(mergedProfiles) > 0 {
		configProfiles = make(map[string]ReviewProfile, len(mergedProfiles))
		resolvedProfiles = make(map[string]ResolvedProfile, len(mergedProfiles))
		for _, name := range sortedConfigKeys(mergedProfiles) {
			profile := cloneReviewProfile(mergedProfiles[name])
			resolved, err := ResolveProfile(reg, profile)
			if err != nil {
				return Config{}, fmt.Errorf("profile %q: %w", name, err)
			}
			configProfiles[name] = profile
			resolvedProfiles[name] = resolved
		}
	}

	applyProfileSelection := func(base Settings, name string) (Settings, error) {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return base, nil
		}
		resolved, ok := resolvedProfiles[trimmed]
		if !ok {
			return Settings{}, fmt.Errorf("selected profile %q is not defined", trimmed)
		}
		return mergeSettings(base, Settings{
			Provider: resolved.Provider,
			Model:    resolved.Model,
			Effort:   resolved.Effort,
		}), nil
	}

	// Apply config layers in ascending precedence. A layer's profile selection
	// sets its selection fields before that layer's explicit fields, then the
	// explicit CLI layer is applied last.
	var merged Settings
	var providerFromProfile bool
	markProfileSelection := func(name string) {
		if strings.TrimSpace(name) == "" {
			return
		}
		resolved, ok := resolvedProfiles[strings.TrimSpace(name)]
		if !ok {
			return
		}
		if strings.TrimSpace(resolved.Provider) != "" || strings.TrimSpace(resolved.Model) != "" {
			providerFromProfile = true
		}
	}
	markExplicitSelection := func(provider, model string) {
		if strings.TrimSpace(provider) != "" || strings.TrimSpace(model) != "" {
			providerFromProfile = false
		}
	}
	for _, layer := range layers {
		docSettings := Settings{
			Provider:     layer.doc.Provider,
			Model:        layer.doc.Model,
			Effort:       layer.doc.Effort,
			Profile:      layer.doc.Profile,
			ModelOptions: layer.doc.ModelOptions,
			Permissions:  layer.doc.Permissions,
		}
		merged, err = applyProfileSelection(merged, layer.doc.Profile)
		if err != nil {
			return Config{}, err
		}
		markProfileSelection(layer.doc.Profile)
		markExplicitSelection(layer.doc.Provider, layer.doc.Model)
		merged = mergeSettings(merged, docSettings)
		if layer.doc.permissionsSet {
			merged.Permissions = cloneReviewPermissions(layer.doc.Permissions)
			if strings.TrimSpace(merged.Permissions.Shell) == "" && len(merged.Permissions.AllowedCommands) == 0 {
				merged.Permissions.Shell = ReviewShellReadOnly
			}
		}
	}
	publication := PublicationPolicy{Approval: PublicationApprovalAdvisory}
	for _, layer := range layers {
		if layer.doc.publicationSet {
			publication = layer.doc.Publication
		}
	}
	config.Publication = publication
	merged, err = applyProfileSelection(merged, opts.Explicit.Profile)
	if err != nil {
		return Config{}, err
	}
	markProfileSelection(opts.Explicit.Profile)
	markExplicitSelection(opts.Explicit.Provider, opts.Explicit.Model)
	config.Settings = mergeSettings(merged, opts.Explicit)
	if selected := strings.TrimSpace(config.Settings.Profile); selected != "" {
		if _, ok := resolvedProfiles[selected]; !ok {
			return Config{}, fmt.Errorf("selected profile %q is not defined", selected)
		}
	}

	normalized, err := normalizeSettings(config.Settings, reg)
	if err != nil {
		return Config{}, err
	}
	config.Settings = normalized
	if hasSettingsValues(opts.Explicit) {
		config.Sources = append(config.Sources, "explicit")
	}
	config.Registry = reg
	config.Profiles = configProfiles
	config.ResolvedProfiles = resolvedProfiles
	config.providerFromProfile = providerFromProfile
	return config, nil
}

// ApplyExplicit applies one explicit settings layer on top of an already
// loaded configuration using Load's precedence: an explicit profile selection
// contributes its provider, model, and effort before explicit provider, model,
// and effort fields, which override that profile pair. It returns a copy and
// updates the profile-selection marker used by RepoOverride.
func (c Config) ApplyExplicit(explicit Settings) (Config, error) {
	out := c
	out.Sources = append([]string(nil), c.Sources...)
	out.Exclusions = append([]string(nil), c.Exclusions...)
	if c.IncludeUntracked != nil {
		value := *c.IncludeUntracked
		out.IncludeUntracked = &value
	}
	if out.Registry == nil {
		return Config{}, fmt.Errorf("config registry is nil")
	}
	merged := out.Settings
	providerFromProfile := out.providerFromProfile
	if name := strings.TrimSpace(explicit.Profile); name != "" {
		profile, err := out.resolveProfileSelection(name)
		if err != nil {
			return Config{}, err
		}
		if profile != nil {
			merged = mergeSettings(merged, Settings{
				Provider: profile.Provider,
				Model:    profile.Model,
				Effort:   profile.Effort,
			})
			if strings.TrimSpace(profile.Provider) != "" || strings.TrimSpace(profile.Model) != "" {
				providerFromProfile = true
			}
		}
	}
	if strings.TrimSpace(explicit.Provider) != "" || strings.TrimSpace(explicit.Model) != "" {
		providerFromProfile = false
	}
	merged = mergeSettings(merged, explicit)
	if selected := strings.TrimSpace(merged.Profile); selected != "" {
		if _, ok := out.ResolvedProfiles[selected]; !ok {
			if _, defined := out.Profiles[selected]; !defined {
				return Config{}, fmt.Errorf("selected profile %q is not defined", selected)
			}
		}
	}
	normalized, err := normalizeSettings(merged, out.Registry)
	if err != nil {
		return Config{}, err
	}
	if hasSettingsValues(explicit) {
		out.Sources = append(out.Sources, "explicit")
	}
	out.Settings = normalized
	out.providerFromProfile = providerFromProfile
	return out, nil
}

// LoadDefault returns the embedded defaults with no personal or project
// configuration.
func LoadDefault() (Config, error) {
	reg, err := DefaultRegistry()
	if err != nil {
		return Config{}, err
	}
	return Config{Registry: reg, Sources: []string{"defaults"}}, nil
}

func trustedProjectRoot(opts LoadOptions) (string, error) {
	project := strings.TrimSpace(opts.ProjectRoot)
	trusted := strings.TrimSpace(opts.TrustedRoot)
	if opts.CI {
		if trusted == "" {
			return "", fmt.Errorf("CI configuration requires a separate trusted root")
		}
		if project != "" && withinProjectRoot(project, trusted) {
			return "", fmt.Errorf("CI trusted root must be separate from the project root")
		}
		return trusted, nil
	}
	if opts.TrustProjectConfig && project != "" {
		return project, nil
	}
	if trusted != "" {
		return trusted, nil
	}
	return "", nil
}

func withinProjectRoot(project, trusted string) bool {
	ca := cleanAbsPath(project)
	cb := cleanAbsPath(trusted)
	if resolved, err := filepath.EvalSymlinks(ca); err == nil {
		ca = resolved
	}
	if resolved, err := filepath.EvalSymlinks(cb); err == nil {
		cb = resolved
	}
	if rel, err := filepath.Rel(ca, cb); err == nil && filepath.IsLocal(rel) {
		return true
	}
	ia, erra := os.Stat(ca)
	ib, errb := os.Stat(cb)
	if erra == nil && errb == nil && os.SameFile(ia, ib) {
		return true
	}
	return false
}

func cleanAbsPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

func readConfigDocument(path string) (*configDocument, bool, error) {
	data, ok, err := readBoundedFile(path)
	if err != nil || !ok {
		return nil, ok, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &configDocument{}, true, nil
	}
	var doc configDocument
	if err := decodeStrictJSON(data, &doc); err != nil {
		return nil, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	if doc.Version != 0 && doc.Version != ConfigVersionV1 && doc.Version != ConfigVersion {
		return nil, false, fmt.Errorf("parse config %s: unsupported config version", path)
	}
	var rawKeys map[string]json.RawMessage
	_ = json.Unmarshal(data, &rawKeys)
	_, hasProfile := rawKeys["profile"]
	_, hasProfiles := rawKeys["profiles"]
	if doc.Version <= ConfigVersionV1 && (hasProfile || hasProfiles || strings.TrimSpace(doc.Profile) != "" || len(doc.Profiles) > 0) {
		return nil, false, fmt.Errorf("parse config %s: profiles require config version %d", path, ConfigVersion)
	}
	_, hasPermissions := rawKeys["permissions"]
	if doc.Version <= ConfigVersionV1 && (hasPermissions || permissionsSpecified(doc.Permissions)) {
		return nil, false, fmt.Errorf("parse config %s: permissions require config version %d", path, ConfigVersion)
	}
	if _, err := NormalizeReviewPermissions(doc.Permissions); err != nil {
		return nil, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	doc.permissionsSet = hasPermissions
	if hasPermissions && strings.TrimSpace(doc.Permissions.Shell) == "" && len(doc.Permissions.AllowedCommands) == 0 {
		// An explicit empty record ({} or {"shell":""}) means read-only and
		// must still replace a lower-precedence policy rather than be ignored.
		doc.Permissions.Shell = ReviewShellReadOnly
	}
	_, hasPublication := rawKeys["publication"]
	if doc.Version <= ConfigVersionV1 && (hasPublication || publicationSpecified(doc.Publication)) {
		return nil, false, fmt.Errorf("parse config %s: publication requires config version %d", path, ConfigVersion)
	}
	publication, err := NormalizePublicationPolicy(doc.Publication)
	if err != nil {
		return nil, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	doc.Publication = publication
	doc.publicationSet = hasPublication
	_, hasExclusions := rawKeys["exclusions"]
	_, hasIncludeUntracked := rawKeys["includeUntracked"]
	if doc.Version <= ConfigVersionV1 && (hasExclusions || hasIncludeUntracked || len(doc.Exclusions) > 0 || doc.IncludeUntracked != nil) {
		return nil, false, fmt.Errorf("parse config %s: exclusions and includeUntracked require config version %d", path, ConfigVersion)
	}
	normalizedExclusions, err := privacy.NormalizeExclusions(doc.Exclusions)
	if err != nil {
		return nil, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	doc.Exclusions = normalizedExclusions
	return &doc, true, nil
}

func readProviderOverlay(path string) (*providerOverlay, bool, error) {
	data, ok, err := readBoundedFile(path)
	if err != nil || !ok {
		return nil, ok, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &providerOverlay{}, true, nil
	}
	var overlay providerOverlay
	if err := decodeStrictJSON(data, &overlay); err != nil {
		return nil, false, fmt.Errorf("parse providers %s: %w", path, err)
	}
	if overlay.Version != 0 && overlay.Version != ConfigVersionV1 && overlay.Version != ConfigVersion && overlay.Version != RegistryVersion {
		return nil, false, fmt.Errorf("parse providers %s: unsupported providers version", path)
	}
	return &overlay, true, nil
}

func readBoundedFile(path string) ([]byte, bool, error) {
	if strings.TrimSpace(path) == "" {
		return nil, false, nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("read %s: path is a directory", path)
	}
	if info.Size() > maxConfigFileBytes {
		return nil, false, fmt.Errorf("read %s: file exceeds size limit", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return nil, false, fmt.Errorf("read %s: file exceeds size limit", path)
	}
	return data, true, nil
}

func applyRegistryOverlay(reg *Registry, builtinProviders, builtinAliases map[string]bool, providers map[string]Provider, aliases map[string]string, source string) error {
	for _, name := range sortedConfigKeys(providers) {
		p := providers[name]
		if !tokenRE.MatchString(name) {
			return fmt.Errorf("%s: invalid provider name %q", source, name)
		}
		if builtinProviders[name] {
			return fmt.Errorf("%s: cannot modify built-in provider %q", source, name)
		}
		h, ok := reg.Harnesses[p.Harness]
		if !ok {
			return fmt.Errorf("%s: provider %q references unknown harness %q", source, name, p.Harness)
		}
		if !h.OptIn {
			return fmt.Errorf("%s: extra providers may only use opt-in harness profiles", source)
		}
		reg.Providers[name] = cloneProvider(p)
	}
	for _, alias := range sortedConfigKeys(aliases) {
		target := aliases[alias]
		if builtinAliases[alias] || builtinProviders[alias] {
			return fmt.Errorf("%s: cannot modify built-in provider alias %q", source, alias)
		}
		if reg.Aliases == nil {
			reg.Aliases = make(map[string]string)
		}
		reg.Aliases[alias] = target
	}
	return nil
}

func appendUniqueStrings(base []string, extra ...string) []string {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	for _, item := range base {
		seen[item] = true
	}
	for _, item := range extra {
		if seen[item] {
			continue
		}
		seen[item] = true
		base = append(base, item)
	}
	return base
}

func sortedConfigKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func mergeSettings(base, overlay Settings) Settings {
	out := base
	hasProvider := strings.TrimSpace(overlay.Provider) != ""
	hasModel := strings.TrimSpace(overlay.Model) != ""
	switch {
	case hasProvider && hasModel:
		out.Provider = overlay.Provider
		out.Model = overlay.Model
	case hasProvider:
		// A provider-only override must not retain a lower layer's model.
		out.Provider = overlay.Provider
		out.Model = ""
	case hasModel:
		// A model-only override must infer its provider instead of reusing a
		// lower layer's provider.
		out.Provider = ""
		out.Model = overlay.Model
	}
	if strings.TrimSpace(overlay.Effort) != "" {
		out.Effort = overlay.Effort
	}
	if strings.TrimSpace(overlay.Profile) != "" {
		out.Profile = strings.TrimSpace(overlay.Profile)
	}
	if permissionsSpecified(overlay.Permissions) {
		out.Permissions = cloneReviewPermissions(overlay.Permissions)
	}
	out.ModelOptions = mergeModelOptions(base.ModelOptions, overlay.ModelOptions)
	return out
}

func hasSettingsValues(s Settings) bool {
	return strings.TrimSpace(s.Provider) != "" || strings.TrimSpace(s.Model) != "" ||
		strings.TrimSpace(s.Effort) != "" || strings.TrimSpace(s.Profile) != "" ||
		len(s.ModelOptions) > 0 || permissionsSpecified(s.Permissions)
}

func normalizeSettings(s Settings, reg *Registry) (Settings, error) {
	out := s
	out.Provider = strings.TrimSpace(out.Provider)
	if out.Provider != "" {
		canonical, err := reg.ResolveProviderName(out.Provider)
		if err != nil {
			return Settings{}, fmt.Errorf("selected provider: %w", err)
		}
		out.Provider = canonical
	}
	out.Model = strings.TrimSpace(out.Model)
	if out.Model != "" {
		if err := validateModelName(out.Model); err != nil {
			return Settings{}, fmt.Errorf("selected model: %w", err)
		}
	}
	out.Effort = strings.TrimSpace(out.Effort)
	if out.Effort != "" && !effortRE.MatchString(out.Effort) {
		return Settings{}, fmt.Errorf("selected effort is invalid")
	}
	out.Profile = strings.TrimSpace(out.Profile)
	out.ModelOptions = mergeModelOptions(nil, out.ModelOptions)
	permissions, err := NormalizeReviewPermissions(out.Permissions)
	if err != nil {
		return Settings{}, err
	}
	out.Permissions = permissions
	return out, nil
}

// Resolve resolves the loaded settings with optional additional explicit
// overrides. Configured settings behave like repository variables; explicit
// overrides take the explicit source.
func (c *Config) Resolve(ctx context.Context, explicit Settings, discovery Discovery, opts CheckOptions) (Selection, error) {
	if c == nil || c.Registry == nil {
		return Selection{}, fmt.Errorf("config registry is nil")
	}
	profile, err := c.resolveProfileSelection(explicit.Profile)
	if err != nil {
		return Selection{}, err
	}
	repoProvider, repoModel := c.RepoOverride()
	if strings.TrimSpace(explicit.Profile) != "" && profile != nil &&
		(strings.TrimSpace(profile.Provider) != "" || strings.TrimSpace(profile.Model) != "") {
		// An explicit profile selection applies its pair before the explicit
		// provider/model fields at the same layer.
		repoProvider, repoModel = "", ""
	}
	input := ResolveInput{
		ExplicitProvider: explicit.Provider,
		ExplicitModel:    explicit.Model,
		RepoProvider:     repoProvider,
		RepoModel:        repoModel,
		Check:            opts,
	}
	var selection Selection
	usesProfile := strings.TrimSpace(explicit.Provider) == "" && strings.TrimSpace(explicit.Model) == "" &&
		strings.TrimSpace(repoProvider) == "" && strings.TrimSpace(repoModel) == "" && profile != nil
	if usesProfile {
		policy, err := ResolveRouting(c.Registry, *profile)
		if err != nil {
			return Selection{}, err
		}
		input.ProfileProvider = profile.Provider
		input.ProfileModel = profile.Model
		selection, err = ResolveProviderWithRouting(ctx, c.Registry, input, discovery, policy)
		if err != nil {
			return Selection{}, err
		}
	} else {
		selection, err = ResolveProvider(ctx, c.Registry, input, discovery)
		if err != nil {
			return Selection{}, err
		}
	}
	effort := strings.TrimSpace(c.Settings.Effort)
	if profile != nil && strings.TrimSpace(explicit.Profile) != "" && strings.TrimSpace(profile.Effort) != "" {
		effort = strings.TrimSpace(profile.Effort)
	} else if effort == "" && profile != nil {
		effort = strings.TrimSpace(profile.Effort)
	}
	if explicitEffort := strings.TrimSpace(explicit.Effort); explicitEffort != "" {
		effort = explicitEffort
	}
	if effort != "" {
		selection.Effort = effort
	}
	return selection, nil
}

// parseModelOptionsFromString is used by ParseModelOptions.
func parseModelOptionsFromString(raw string) (ModelOptions, error) {
	if strings.TrimSpace(raw) == "" {
		return ModelOptions{}, nil
	}
	var opts ModelOptions
	if err := decodeJSONModelOptions([]byte(raw), &opts); err != nil {
		return nil, err
	}
	return opts, nil
}

// ModelConfig is one OpenCode-style provider/model override. Explicit
// settings/headers/body are honored as-is; a bare override is stored in Body.
type ModelConfig struct {
	Settings map[string]any `json:"settings,omitempty"`
	Headers  map[string]any `json:"headers,omitempty"`
	Body     map[string]any `json:"body,omitempty"`
}

// ProviderModelConfigs maps provider IDs to model overrides for one selector.
type ProviderModelConfigs map[string]ModelConfig

// ModelOptions maps a full model selector (or bare model ID) to provider
// overrides.
type ModelOptions map[string]ProviderModelConfigs

// ParseModelOptions parses and validates a model-options JSON object.
func ParseModelOptions(raw string) (ModelOptions, error) {
	return parseModelOptionsFromString(raw)
}

func (m *ModelOptions) UnmarshalJSON(data []byte) error {
	return decodeJSONModelOptions(data, m)
}

func decodeJSONModelOptions(data []byte, out *ModelOptions) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*out = nil
		return nil
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("model options must be a JSON object")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("model options must be a JSON object: %w", err)
	}
	result := make(ModelOptions, len(raw))
	for selector, selectorRaw := range raw {
		if strings.TrimSpace(selector) == "" || strings.ContainsAny(selector, "\x00\r\n") {
			return fmt.Errorf("model options selector must not be empty")
		}
		var providers map[string]json.RawMessage
		if err := decodeRawObject(selectorRaw, &providers); err != nil {
			return fmt.Errorf("provider options for %q must be an object", selector)
		}
		configs := make(ProviderModelConfigs, len(providers))
		for providerName, rawValue := range providers {
			if strings.TrimSpace(providerName) == "" {
				return fmt.Errorf("provider options for %q must name a provider", selector)
			}
			var fields map[string]json.RawMessage
			if err := decodeRawObject(rawValue, &fields); err != nil {
				return fmt.Errorf("provider options for %q must be an object", selector)
			}
			structured := false
			for _, key := range []string{"settings", "headers", "body"} {
				if _, ok := fields[key]; ok {
					structured = true
				}
			}
			cfg := ModelConfig{}
			if structured {
				for key := range fields {
					if key != "settings" && key != "headers" && key != "body" {
						return fmt.Errorf("provider options for %q contain unsupported key %q", selector, key)
					}
				}
				for key, rawField := range fields {
					obj, err := decodeAnyObject(rawField)
					if err != nil {
						return fmt.Errorf("%s for %q must be an object", key, selector)
					}
					switch key {
					case "settings":
						cfg.Settings = obj
					case "headers":
						if err := validateModelHeaders(obj, selector); err != nil {
							return err
						}
						cfg.Headers = obj
					case "body":
						cfg.Body = obj
					}
				}
			} else {
				obj, err := decodeAnyObject(rawValue)
				if err != nil {
					return fmt.Errorf("provider options for %q must be an object", selector)
				}
				cfg.Body = obj
			}
			configs[providerName] = cfg
		}
		result[selector] = configs
	}
	*out = result
	return nil
}

func decodeRawObject(data []byte, out *map[string]json.RawMessage) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("not an object")
	}
	if err := json.Unmarshal(trimmed, out); err != nil || *out == nil {
		return fmt.Errorf("not an object")
	}
	return nil
}

func decodeAnyObject(data []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("not an object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, fmt.Errorf("not an object")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("not an object")
	}
	return obj, nil
}

func validateModelHeaders(headers map[string]any, selector string) error {
	for key, value := range headers {
		if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\x00\r\n:") {
			return fmt.Errorf("header for %q has an invalid name", selector)
		}
		if isSensitiveHeaderName(key) {
			return fmt.Errorf("header for %q must not carry credentials; configure authEnvVars instead", selector)
		}
		if _, ok := value.(string); !ok {
			return fmt.Errorf("header values for %q must be strings", selector)
		}
	}
	return nil
}

// LookupModelOptions resolves the OpenCode provider ID, base model ID (with
// any #variant stripped), and matching model override for a selected model.
func LookupModelOptions(opts ModelOptions, providerName, model string) (ocProvider, ocModel string, cfg ModelConfig, ok bool) {
	modelBase := model
	if hash := strings.IndexByte(modelBase, '#'); hash >= 0 {
		modelBase = modelBase[:hash]
	}
	parts := strings.Split(modelBase, "/")
	if len(parts) > 1 {
		ocProvider = parts[0]
		ocModel = strings.Join(parts[1:], "/")
	} else {
		ocProvider = providerName
		ocModel = modelBase
	}
	if strings.TrimSpace(ocProvider) == "" {
		ocProvider = providerName
	}
	if len(opts) == 0 {
		return ocProvider, ocModel, ModelConfig{}, false
	}
	var byProvider ProviderModelConfigs
	if value, found := opts[model]; found {
		byProvider = value
	} else if value, found := opts[modelBase]; found {
		byProvider = value
	} else if value, found := opts[ocModel]; found {
		byProvider = value
	}
	if len(byProvider) == 0 {
		return ocProvider, ocModel, ModelConfig{}, false
	}
	if value, found := byProvider[ocProvider]; found {
		return ocProvider, ocModel, cloneModelConfig(value), true
	}
	if len(byProvider) == 1 {
		for _, value := range byProvider {
			return ocProvider, ocModel, cloneModelConfig(value), true
		}
	}
	return ocProvider, ocModel, ModelConfig{}, false
}

func mergeModelOptions(base, overlay ModelOptions) ModelOptions {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	out := make(ModelOptions, len(base)+len(overlay))
	for selector, configs := range base {
		copied := make(ProviderModelConfigs, len(configs))
		for name, cfg := range configs {
			copied[name] = cloneModelConfig(cfg)
		}
		out[selector] = copied
	}
	for selector, configs := range overlay {
		if out[selector] == nil {
			out[selector] = make(ProviderModelConfigs, len(configs))
		}
		for name, cfg := range configs {
			out[selector][name] = cloneModelConfig(cfg)
		}
	}
	return out
}

func cloneModelConfig(cfg ModelConfig) ModelConfig {
	return ModelConfig{
		Settings: cloneAnyMap(cfg.Settings),
		Headers:  cloneAnyMap(cfg.Headers),
		Body:     cloneAnyMap(cfg.Body),
	}
}

func cloneAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneAnyMap(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneAny(item)
		}
		return out
	default:
		return value
	}
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}
