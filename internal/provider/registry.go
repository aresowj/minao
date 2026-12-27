// Package provider owns the Minao provider registry and configuration
// loading. Provider, harness, and skill defaults are embedded data; selection
// is pure logic over that data plus injected discovery.
package provider

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/review"
)

const (
	// RegistryVersion is the schema version of the full provider registry.
	RegistryVersion = 2
	// SkillsVersion is the schema version of the pinned skills manifest.
	SkillsVersion = 1

	// ProjectConfigDir is the project-relative trusted configuration directory.
	ProjectConfigDir = ".minao"
	// PersonalProvidersFileName is the registry overlay file in the personal
	// Minao configuration directory.
	PersonalProvidersFileName = "providers.json"

	defaultProfileAuthPath = "~/.local/share/opencode/auth.json"
)

// Capabilities is the technical capability declaration shared with the review
// contracts.
type Capabilities = review.Capabilities

//go:embed assets/providers.json
var defaultProvidersJSON []byte

//go:embed assets/skills.json
var defaultSkillsJSON []byte

// Registry is the provider routing data: providers, harnesses, fallback order,
// labels, aliases, and the fixed policy fields.
//
// AllowCommentModelOverride, AllowedCommentAssociations, and ReviewLabels are
// legacy GitHub trigger configuration compatibility fields. They are validated
// here so configuration cannot weaken policy, but runtime GitHub code
// (internal/integration/github/intake) owns their interpretation; provider
// resolution and the review engine do not consume them.
type Registry struct {
	Schema          string `json:"$schema,omitempty"`
	Version         int    `json:"version"`
	DefaultProvider string `json:"defaultProvider"`
	// AllowCommentModelOverride is a legacy GitHub trigger configuration
	// compatibility field; validated here, interpreted by GitHub runtime code.
	AllowCommentModelOverride bool            `json:"allowCommentModelOverride"`
	FallbackList              []FallbackEntry `json:"fallbackList"`
	// AllowedCommentAssociations is a legacy GitHub trigger configuration
	// compatibility field; validated here, interpreted by GitHub runtime code.
	AllowedCommentAssociations []string `json:"allowedCommentAssociations,omitempty"`
	// ReviewLabels is a legacy GitHub trigger configuration compatibility
	// field; validated here, interpreted by GitHub runtime code.
	ReviewLabels map[string]string   `json:"reviewLabels,omitempty"`
	Aliases      map[string]string   `json:"aliases,omitempty"`
	Providers    map[string]Provider `json:"providers"`
	Harnesses    map[string]Harness  `json:"harnesses"`
}

// FallbackEntry is one ordered automatic candidate.
type FallbackEntry struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// Provider describes a model provider and how its routing and credentials are
// discovered. Credentials are always named by environment variable names or
// profile paths, never by value.
type Provider struct {
	DisplayName             string        `json:"displayName,omitempty"`
	Harness                 string        `json:"harness"`
	OpenWeight              bool          `json:"openWeight"`
	ManualOnly              bool          `json:"manualOnly,omitempty"`
	Model                   string        `json:"model"`
	ModelNote               string        `json:"modelNote,omitempty"`
	Effort                  string        `json:"effort,omitempty"`
	AuthEnvVars             []string      `json:"authEnvVars,omitempty"`
	CandidateEnvVars        []string      `json:"candidateEnvVars,omitempty"`
	ProbeEnvVar             string        `json:"probeEnvVar,omitempty"`
	ProfilePaths            []string      `json:"profilePaths,omitempty"`
	ProfileAuthKey          string        `json:"profileAuthKey,omitempty"`
	ProfileAuthPath         string        `json:"profileAuthPath,omitempty"`
	ProfileAuthFirst        bool          `json:"profileAuthFirst,omitempty"`
	ProfilePresenceFallback bool          `json:"profilePresenceFallback,omitempty"`
	AuthProbe               *AuthProbe    `json:"authProbe,omitempty"`
	BaseURL                 string        `json:"baseURL,omitempty"`
	Capabilities            *Capabilities `json:"capabilities,omitempty"`
}

// AuthProbe is a declarative zero-token availability check performed only by
// injected discovery. Secret values are read by the discovery implementation
// from the named environment variables.
type AuthProbe struct {
	Kind           string            `json:"kind"`
	EnvVar         string            `json:"envVar"`
	BaseURLEnvVar  string            `json:"baseURLEnvVar,omitempty"`
	DefaultBaseURL string            `json:"defaultBaseURL"`
	Path           string            `json:"path"`
	Header         string            `json:"header"`
	Prefix         string            `json:"prefix,omitempty"`
	ExtraHeaders   map[string]string `json:"extraHeaders,omitempty"`
}

// Harness describes a CLI or HTTP invocation profile. A harness never owns a
// model.
type Harness struct {
	DisplayName       string       `json:"displayName,omitempty"`
	Kind              string       `json:"kind,omitempty"`
	Binary            string       `json:"binary,omitempty"`
	FallbackBinaries  []string     `json:"fallbackBinaries,omitempty"`
	InstallNpmPackage string       `json:"installNpmPackage,omitempty"`
	InstallNpmVersion string       `json:"installNpmVersion,omitempty"`
	PromptFile        string       `json:"promptFile,omitempty"`
	InvokeMode        string       `json:"invokeMode,omitempty"`
	AllowedTools      []string     `json:"allowedTools,omitempty"`
	DoctorArgs        []string     `json:"doctorArgs,omitempty"`
	ReviewArgs        []string     `json:"reviewArgs,omitempty"`
	TimeoutSeconds    int          `json:"timeoutSeconds"`
	MaxSteps          int          `json:"maxSteps,omitempty"`
	OptIn             bool         `json:"optIn,omitempty"`
	Capabilities      Capabilities `json:"capabilities"`
}

// Skill is one commit-pinned generic skill default.
type Skill struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Commit      string `json:"commit"`
	Path        string `json:"path"`
	Entrypoint  string `json:"entrypoint"`
	Description string `json:"description,omitempty"`
}

// SkillsManifest is the embedded pinned skills document.
type SkillsManifest struct {
	Schema  string  `json:"$schema,omitempty"`
	Version int     `json:"version"`
	Skills  []Skill `json:"skills"`
}

// ResolvedProvider is a validated provider plus its canonical name and harness.
type ResolvedProvider struct {
	Name        string
	Provider    Provider
	HarnessName string
	Harness     Harness
}

// DefaultRegistryJSON returns a copy of the embedded default registry JSON.
func DefaultRegistryJSON() []byte {
	return append([]byte(nil), defaultProvidersJSON...)
}

// DefaultSkillsJSON returns a copy of the embedded default skills JSON.
func DefaultSkillsJSON() []byte {
	return append([]byte(nil), defaultSkillsJSON...)
}

// DefaultRegistry parses, validates, and returns a fresh copy of the embedded
// provider registry.
func DefaultRegistry() (*Registry, error) {
	var reg Registry
	if err := decodeStrictJSON(defaultProvidersJSON, &reg); err != nil {
		return nil, fmt.Errorf("embedded provider registry: %w", err)
	}
	if err := reg.Validate(); err != nil {
		return nil, fmt.Errorf("embedded provider registry: %w", err)
	}
	return &reg, nil
}

// DefaultSkills parses and validates the embedded generic pinned skills.
func DefaultSkills() (SkillsManifest, error) {
	var manifest SkillsManifest
	if err := decodeStrictJSON(defaultSkillsJSON, &manifest); err != nil {
		return SkillsManifest{}, fmt.Errorf("embedded skills manifest: %w", err)
	}
	if err := manifest.Validate(); err != nil {
		return SkillsManifest{}, fmt.Errorf("embedded skills manifest: %w", err)
	}
	return manifest, nil
}

// Validate checks that a skills manifest carries complete, safe commit pins.
func (m SkillsManifest) Validate() error {
	if m.Version != SkillsVersion {
		return fmt.Errorf("skills manifest version must be %d", SkillsVersion)
	}
	if len(m.Skills) == 0 {
		return fmt.Errorf("skills manifest has no skills")
	}
	seen := make(map[string]bool, len(m.Skills))
	for i, skill := range m.Skills {
		if err := skill.Validate(); err != nil {
			return fmt.Errorf("skills[%d]: %w", i, err)
		}
		if seen[skill.Name] {
			return fmt.Errorf("skills[%d]: duplicate skill name %q", i, skill.Name)
		}
		seen[skill.Name] = true
	}
	return nil
}

// Validate checks one pinned skill entry without fetching its contents.
func (s Skill) Validate() error {
	if !skillNameRE.MatchString(s.Name) {
		return fmt.Errorf("invalid skill name")
	}
	if !repoNameRE.MatchString(s.Repo) {
		return fmt.Errorf("skill %q has an invalid repo", s.Name)
	}
	if !review.ValidPinnedCommit(s.Commit) {
		return fmt.Errorf("skill %q must pin a full 40- or 64-character lowercase commit SHA", s.Name)
	}
	if err := validateRelativeAssetPath(s.Path); err != nil {
		return fmt.Errorf("skill %q path: %w", s.Name, err)
	}
	if err := validateRelativeAssetPath(s.Entrypoint); err != nil {
		return fmt.Errorf("skill %q entrypoint: %w", s.Name, err)
	}
	if len(s.Description) > 1024 {
		return fmt.Errorf("skill %q description is too long", s.Name)
	}
	return nil
}

var (
	tokenRE             = regexp.MustCompile(`^[a-z][a-z0-9._-]*$`)
	envVarRE            = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	semverRE            = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	effortRE            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	profileKeyRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	skillNameRE         = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	repoNameRE          = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	allowedMediaTypes   = map[string]bool{"image/png": true, "image/jpeg": true, "image/webp": true}
	allowedAssociations = map[string]bool{"OWNER": true, "MEMBER": true, "COLLABORATOR": true}
	sensitiveHeaders    = map[string]bool{
		"authorization":       true,
		"proxy-authorization": true,
		"cookie":              true,
		"set-cookie":          true,
		"x-api-key":           true,
		"api-key":             true,
		"x-auth-token":        true,
	}
)

func isSensitiveHeaderName(name string) bool {
	return sensitiveHeaders[strings.ToLower(strings.TrimSpace(name))]
}

// Clone returns a deep copy of the registry.
func (r *Registry) Clone() *Registry {
	if r == nil {
		return nil
	}
	n := *r
	n.FallbackList = append([]FallbackEntry(nil), r.FallbackList...)
	n.AllowedCommentAssociations = append([]string(nil), r.AllowedCommentAssociations...)
	n.ReviewLabels = cloneStringMap(r.ReviewLabels)
	n.Aliases = cloneStringMap(r.Aliases)
	n.Providers = make(map[string]Provider, len(r.Providers))
	for name, p := range r.Providers {
		n.Providers[name] = cloneProvider(p)
	}
	n.Harnesses = make(map[string]Harness, len(r.Harnesses))
	for name, h := range r.Harnesses {
		n.Harnesses[name] = cloneHarness(h)
	}
	return &n
}

func cloneProvider(p Provider) Provider {
	p.AuthEnvVars = append([]string(nil), p.AuthEnvVars...)
	p.CandidateEnvVars = append([]string(nil), p.CandidateEnvVars...)
	p.ProfilePaths = append([]string(nil), p.ProfilePaths...)
	if p.AuthProbe != nil {
		probe := *p.AuthProbe
		probe.ExtraHeaders = cloneStringMap(p.AuthProbe.ExtraHeaders)
		p.AuthProbe = &probe
	}
	if p.Capabilities != nil {
		caps := cloneCapabilities(*p.Capabilities)
		p.Capabilities = &caps
	}
	return p
}

func cloneHarness(h Harness) Harness {
	h.FallbackBinaries = append([]string(nil), h.FallbackBinaries...)
	h.AllowedTools = append([]string(nil), h.AllowedTools...)
	h.DoctorArgs = append([]string(nil), h.DoctorArgs...)
	h.ReviewArgs = append([]string(nil), h.ReviewArgs...)
	h.Capabilities = cloneCapabilities(h.Capabilities)
	return h
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func cloneCapabilities(c Capabilities) Capabilities {
	c.SupportedMediaTypes = append([]string(nil), c.SupportedMediaTypes...)
	return c
}

// Validate checks registry invariants that must remain true for every config
// source. Policy fields cannot be weakened by configuration.
func (r *Registry) Validate() error {
	if r == nil {
		return fmt.Errorf("registry is nil")
	}
	if r.Version != RegistryVersion {
		return fmt.Errorf("registry version must be %d", RegistryVersion)
	}
	if len(r.Providers) == 0 {
		return fmt.Errorf("registry has no providers")
	}
	if len(r.Harnesses) == 0 {
		return fmt.Errorf("registry has no harnesses")
	}
	for _, name := range sortedKeys(r.Harnesses) {
		if err := validateHarnessEntry(name, r.Harnesses[name]); err != nil {
			return err
		}
	}
	for _, name := range sortedKeys(r.Providers) {
		if err := validateProviderEntry(r, name, r.Providers[name]); err != nil {
			return err
		}
	}
	if err := r.validateAliases(); err != nil {
		return err
	}
	if r.AllowCommentModelOverride {
		return fmt.Errorf("allowCommentModelOverride must remain false")
	}
	for _, assoc := range r.AllowedCommentAssociations {
		if !allowedAssociations[assoc] {
			return fmt.Errorf("unsupported allowedCommentAssociations entry")
		}
	}
	if strings.TrimSpace(r.DefaultProvider) == "" {
		return fmt.Errorf("defaultProvider is required")
	}
	defaultName, err := r.resolveProviderName(r.DefaultProvider)
	if err != nil {
		return fmt.Errorf("defaultProvider: %w", err)
	}
	defaultProvider := r.Providers[defaultName]
	if defaultProvider.ManualOnly {
		return fmt.Errorf("manual-only provider %q cannot be the default provider", defaultName)
	}
	for i, entry := range r.FallbackList {
		if strings.TrimSpace(entry.Provider) == "" {
			return fmt.Errorf("fallbackList[%d].provider is required", i)
		}
		canonical, err := r.resolveProviderName(entry.Provider)
		if err != nil {
			return fmt.Errorf("fallbackList[%d]: %w", i, err)
		}
		p := r.Providers[canonical]
		if p.ManualOnly {
			return fmt.Errorf("manual-only provider %q cannot be in fallbackList", canonical)
		}
		h := r.Harnesses[p.Harness]
		if h.OptIn {
			return fmt.Errorf("opt-in harness %q for provider %q cannot be in fallbackList", p.Harness, canonical)
		}
		if err := validateModelName(entry.Model); err != nil {
			return fmt.Errorf("fallbackList[%d].model: %w", i, err)
		}
	}
	for label, name := range r.ReviewLabels {
		if strings.TrimSpace(label) == "" {
			return fmt.Errorf("reviewLabels contains an empty label")
		}
		if label != "ai-review" && !strings.HasPrefix(label, "ai-review:") {
			return fmt.Errorf("reviewLabels key %q must be %q or start with %q", label, "ai-review", "ai-review:")
		}
		if _, err := r.resolveProviderName(name); err != nil {
			return fmt.Errorf("reviewLabels[%q]: %w", label, err)
		}
	}
	return nil
}

func (r *Registry) validateAliases() error {
	for alias, target := range r.Aliases {
		if !tokenRE.MatchString(alias) {
			return fmt.Errorf("invalid provider alias %q", alias)
		}
		if _, exists := r.Providers[alias]; exists {
			return fmt.Errorf("provider alias %q collides with a provider name", alias)
		}
		if _, exists := r.Harnesses[alias]; exists {
			return fmt.Errorf("provider alias %q collides with a harness name", alias)
		}
		if _, exists := r.Providers[target]; !exists {
			return fmt.Errorf("provider alias %q references unknown provider", alias)
		}
		if _, isAlias := r.Aliases[target]; isAlias {
			return fmt.Errorf("provider alias %q must reference a canonical provider", alias)
		}
	}
	return nil
}

func validateHarnessEntry(name string, h Harness) error {
	if !tokenRE.MatchString(name) {
		return fmt.Errorf("invalid harness name %q", name)
	}
	kind := h.Kind
	if kind == "" {
		kind = "cli"
	}
	switch kind {
	case "cli":
		if err := validateBinaryName(h.Binary, true); err != nil {
			return fmt.Errorf("harness %q binary: %w", name, err)
		}
		for _, fb := range h.FallbackBinaries {
			if err := validateBinaryName(fb, false); err != nil {
				return fmt.Errorf("harness %q fallbackBinaries: %w", name, err)
			}
		}
		if (h.InstallNpmPackage == "") != (h.InstallNpmVersion == "") {
			return fmt.Errorf("harness %q must pin both installNpmPackage and installNpmVersion", name)
		}
		if h.InstallNpmPackage != "" && !semverRE.MatchString(h.InstallNpmVersion) {
			return fmt.Errorf("harness %q installNpmVersion must be an exact semantic version", name)
		}
	case "http":
		if h.Binary != "" || len(h.FallbackBinaries) > 0 {
			return fmt.Errorf("HTTP harness %q must not declare a binary", name)
		}
		if h.InstallNpmPackage != "" || h.InstallNpmVersion != "" {
			return fmt.Errorf("HTTP harness %q must not declare an npm package", name)
		}
	default:
		return fmt.Errorf("harness %q has unsupported kind", name)
	}
	if h.PromptFile != "" {
		if err := validateRelativeAssetPath(h.PromptFile); err != nil {
			return fmt.Errorf("harness %q promptFile: %w", name, err)
		}
	}
	if h.TimeoutSeconds <= 0 || h.TimeoutSeconds > 86400 {
		return fmt.Errorf("harness %q timeoutSeconds must be between 1 and 86400", name)
	}
	if h.MaxSteps < 0 || h.MaxSteps > 1000 {
		return fmt.Errorf("harness %q maxSteps is out of range", name)
	}
	for _, arg := range append(append([]string{}, h.DoctorArgs...), h.ReviewArgs...) {
		if len(arg) > 4096 || strings.ContainsAny(arg, "\x00\r\n") {
			return fmt.Errorf("harness %q contains an unsafe argument", name)
		}
	}
	if err := validateDeclaredCapabilities(h.Capabilities, true); err != nil {
		return fmt.Errorf("harness %q capabilities: %w", name, err)
	}
	if h.Capabilities.MaxTimeoutSeconds > 0 && h.TimeoutSeconds > h.Capabilities.MaxTimeoutSeconds {
		return fmt.Errorf("harness %q timeoutSeconds exceeds its capability bound", name)
	}
	return nil
}

func validateProviderEntry(r *Registry, name string, p Provider) error {
	if !tokenRE.MatchString(name) {
		return fmt.Errorf("invalid provider name %q", name)
	}
	if strings.TrimSpace(p.Harness) == "" {
		return fmt.Errorf("Provider %q does not declare a harness.", name)
	}
	h, ok := r.Harnesses[p.Harness]
	if !ok {
		return fmt.Errorf("provider %q references unknown harness %q", name, p.Harness)
	}
	if p.OpenWeight && p.Harness != "opencode" {
		return fmt.Errorf("Open-weight provider %q must use the opencode harness (got %q).", name, p.Harness)
	}
	if err := validateModelName(p.Model); err != nil {
		return fmt.Errorf("provider %q model: %w", name, err)
	}
	if p.Effort != "" && !effortRE.MatchString(p.Effort) {
		return fmt.Errorf("provider %q effort is invalid", name)
	}
	if len(p.DisplayName) > 200 || len(p.ModelNote) > 1024 {
		return fmt.Errorf("provider %q metadata is too long", name)
	}
	authEnvSet := make(map[string]bool, len(p.AuthEnvVars))
	for _, env := range p.AuthEnvVars {
		if err := validateEnvName(env); err != nil {
			return fmt.Errorf("provider %q authEnvVars must contain environment variable names, not values", name)
		}
		if env == "CLAUDE_CODE_OAUTH_TOKEN" && (p.Harness != "claude" || p.ProbeEnvVar == env) {
			return fmt.Errorf("provider %q: CLAUDE_CODE_OAUTH_TOKEN is reserved for Claude Code and cannot be used for API probes", name)
		}
		if authEnvSet[env] {
			return fmt.Errorf("provider %q authEnvVars contains duplicate %s", name, env)
		}
		authEnvSet[env] = true
	}
	candidateSet := make(map[string]bool, len(p.CandidateEnvVars))
	for _, env := range p.CandidateEnvVars {
		if err := validateEnvName(env); err != nil {
			return fmt.Errorf("provider %q candidateEnvVars must contain environment variable names, not values", name)
		}
		if !authEnvSet[env] {
			return fmt.Errorf("provider %q candidateEnvVars entry %s is not declared in authEnvVars", name, env)
		}
		if candidateSet[env] {
			return fmt.Errorf("provider %q candidateEnvVars contains duplicate %s", name, env)
		}
		candidateSet[env] = true
	}
	if p.ProbeEnvVar != "" {
		if err := validateEnvName(p.ProbeEnvVar); err != nil {
			return fmt.Errorf("provider %q probeEnvVar must be an environment variable name", name)
		}
		if !authEnvSet[p.ProbeEnvVar] {
			return fmt.Errorf("provider %q probeEnvVar %s is not declared in authEnvVars", name, p.ProbeEnvVar)
		}
	}
	if p.ProfileAuthKey != "" {
		if !profileKeyRE.MatchString(p.ProfileAuthKey) {
			return fmt.Errorf("provider %q profileAuthKey is invalid", name)
		}
	}
	if p.ProfileAuthPath != "" {
		if p.ProfileAuthKey == "" {
			return fmt.Errorf("provider %q profileAuthPath requires profileAuthKey", name)
		}
		if err := validateProfilePath(p.ProfileAuthPath); err != nil {
			return fmt.Errorf("provider %q profileAuthPath: %w", name, err)
		}
	}
	for _, path := range p.ProfilePaths {
		if err := validateProfilePath(path); err != nil {
			return fmt.Errorf("provider %q profilePaths: %w", name, err)
		}
	}
	if p.ProbeEnvVar != "" && p.AuthProbe == nil {
		return fmt.Errorf("provider %q probeEnvVar requires authProbe", name)
	}
	if p.AuthProbe != nil {
		if p.ProbeEnvVar == "" {
			return fmt.Errorf("provider %q authProbe requires probeEnvVar", name)
		}
		if err := validateAuthProbe(p.AuthProbe, p.ProbeEnvVar); err != nil {
			return fmt.Errorf("provider %q authProbe: %w", name, err)
		}
	}
	if h.Kind == "http" {
		if p.BaseURL == "" {
			return fmt.Errorf("HTTP provider %q requires baseURL", name)
		}
	} else if p.BaseURL != "" {
		return fmt.Errorf("provider %q may not declare baseURL for harness %q", name, p.Harness)
	}
	if p.BaseURL != "" {
		if err := validateBaseURL(p.BaseURL); err != nil {
			return fmt.Errorf("provider %q baseURL: %w", name, err)
		}
	}
	if p.Capabilities != nil {
		if err := validateDeclaredCapabilities(*p.Capabilities, false); err != nil {
			return fmt.Errorf("provider %q capabilities: %w", name, err)
		}
		if err := validateNarrowerCapabilities(*p.Capabilities, h.Capabilities); err != nil {
			return fmt.Errorf("provider %q capabilities: %w", name, err)
		}
	}
	return nil
}

func validateAuthProbe(probe *AuthProbe, probeEnvVar string) error {
	switch probe.Kind {
	case "balance", "http_status":
	default:
		return fmt.Errorf("unsupported probe kind")
	}
	if !envVarRE.MatchString(probe.EnvVar) {
		return fmt.Errorf("envVar must be an environment variable name")
	}
	if probe.EnvVar != probeEnvVar {
		return fmt.Errorf("envVar must match probeEnvVar")
	}
	if probe.BaseURLEnvVar != "" && !envVarRE.MatchString(probe.BaseURLEnvVar) {
		return fmt.Errorf("baseURLEnvVar must be an environment variable name")
	}
	if err := validateBaseURL(probe.DefaultBaseURL); err != nil {
		return fmt.Errorf("defaultBaseURL: %w", err)
	}
	if !strings.HasPrefix(probe.Path, "/") || strings.Contains(probe.Path, "..") || strings.ContainsAny(probe.Path, "\x00\r\n") {
		return fmt.Errorf("path must be an absolute URL path")
	}
	if strings.TrimSpace(probe.Header) == "" || strings.ContainsAny(probe.Header, "\x00\r\n:") {
		return fmt.Errorf("header is invalid")
	}
	if strings.ContainsAny(probe.Prefix, "\x00\r\n") {
		return fmt.Errorf("prefix is invalid")
	}
	for key, value := range probe.ExtraHeaders {
		if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "\x00\r\n:") {
			return fmt.Errorf("extraHeaders contains an invalid header name")
		}
		if isSensitiveHeaderName(key) {
			return fmt.Errorf("extraHeaders must not carry credentials; use authEnvVars")
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("extraHeaders contains an invalid header value")
		}
	}
	return nil
}

func validateDeclaredCapabilities(c Capabilities, harness bool) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if !c.ReadOnly {
		return fmt.Errorf("read_only must remain true")
	}
	if harness {
		if c.MaxInputBytes <= 0 {
			return fmt.Errorf("max_input_bytes must be positive")
		}
		if c.MaxTimeoutSeconds <= 0 {
			return fmt.Errorf("max_timeout_seconds must be positive")
		}
	} else {
		if c.MaxInputBytes <= 0 || c.MaxTimeoutSeconds <= 0 {
			return fmt.Errorf("max_input_bytes and max_timeout_seconds must be positive")
		}
	}
	for _, media := range c.SupportedMediaTypes {
		if !allowedMediaTypes[media] {
			return fmt.Errorf("unsupported media type")
		}
	}
	return nil
}

func validateNarrowerCapabilities(provider, harness Capabilities) error {
	if provider.MaxInputBytes > harness.MaxInputBytes {
		return fmt.Errorf("max_input_bytes must not exceed the harness bound")
	}
	if provider.MaxTimeoutSeconds > harness.MaxTimeoutSeconds {
		return fmt.Errorf("max_timeout_seconds must not exceed the harness bound")
	}
	allowed := make(map[string]bool, len(harness.SupportedMediaTypes))
	for _, media := range harness.SupportedMediaTypes {
		allowed[media] = true
	}
	for _, media := range provider.SupportedMediaTypes {
		if !allowed[media] {
			return fmt.Errorf("supported_media_types must be a subset of the harness declaration")
		}
	}
	return nil
}

func validateModelName(model string) error {
	if strings.TrimSpace(model) == "" {
		return fmt.Errorf("model is required")
	}
	if len(model) > 512 || strings.ContainsAny(model, " \t\r\n\x00") {
		return fmt.Errorf("model must be a single non-empty token")
	}
	return nil
}

func validateEnvName(name string) error {
	if !envVarRE.MatchString(name) || len(name) > 128 {
		return fmt.Errorf("invalid environment variable name")
	}
	return nil
}

func validateProfilePath(path string) error {
	if strings.TrimSpace(path) == "" || len(path) > 1024 || strings.ContainsAny(path, "\x00\r\n") {
		return fmt.Errorf("invalid profile path")
	}
	return nil
}

func validateBinaryName(name string, required bool) error {
	if name == "" {
		if required {
			return fmt.Errorf("is required")
		}
		return nil
	}
	if len(name) > 128 || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") {
		return fmt.Errorf("must be a bare command name")
	}
	return nil
}

func validateRelativeAssetPath(path string) error {
	if path == "" || len(path) > 1024 || strings.ContainsAny(path, "\x00\r\n\\") {
		return fmt.Errorf("must be a relative path")
	}
	if strings.HasPrefix(path, "/") || filepath.IsAbs(path) {
		return fmt.Errorf("must be relative")
	}
	for _, segment := range strings.Split(strings.TrimSuffix(path, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("must not contain empty or parent segments")
		}
	}
	return nil
}

func validateBaseURL(raw string) error {
	if raw == "" || raw != strings.TrimSpace(raw) || strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("invalid URL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL")
	}
	if u.User != nil {
		return fmt.Errorf("must not contain credentials")
	}
	if u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must be an absolute base URL without query or fragment")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("http is allowed only for loopback hosts; use https")
	default:
		return fmt.Errorf("unsupported URL scheme")
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ResolveProviderName normalizes a provider name or configured alias to its
// canonical provider key.
func (r *Registry) ResolveProviderName(name string) (string, error) {
	if r == nil {
		return "", fmt.Errorf("registry is nil")
	}
	return r.resolveProviderName(name)
}

func (r *Registry) resolveProviderName(name string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(name))
	if normalized == "" {
		return "", fmt.Errorf("provider name is required")
	}
	if _, ok := r.Providers[normalized]; ok {
		return normalized, nil
	}
	if target, ok := r.Aliases[normalized]; ok {
		if _, exists := r.Providers[target]; exists {
			return target, nil
		}
	}
	valid := sortedKeys(r.Providers)
	return "", fmt.Errorf("Unsupported provider %q. Supported providers: %s", name, strings.Join(valid, ", "))
}

// ValidateProvider resolves a provider and validates its harness invariant.
func (r *Registry) ValidateProvider(name string) (ResolvedProvider, error) {
	if r == nil {
		return ResolvedProvider{}, fmt.Errorf("registry is nil")
	}
	canonical, err := r.resolveProviderName(name)
	if err != nil {
		return ResolvedProvider{}, err
	}
	p, ok := r.Providers[canonical]
	if !ok {
		return ResolvedProvider{}, fmt.Errorf("Unsupported provider %q", name)
	}
	if strings.TrimSpace(p.Harness) == "" {
		return ResolvedProvider{}, fmt.Errorf("Provider %q does not declare a harness.", canonical)
	}
	h, ok := r.Harnesses[p.Harness]
	if !ok {
		return ResolvedProvider{}, fmt.Errorf("provider %q references unknown harness %q", canonical, p.Harness)
	}
	if p.OpenWeight && p.Harness != "opencode" {
		return ResolvedProvider{}, fmt.Errorf("Open-weight provider %q must use the opencode harness (got %q).", canonical, p.Harness)
	}
	return ResolvedProvider{Name: canonical, Provider: p, HarnessName: p.Harness, Harness: h}, nil
}

// LookupProvider is an alias for ValidateProvider used by callers that want
// the validated provider record.
func (r *Registry) LookupProvider(name string) (ResolvedProvider, error) {
	return r.ValidateProvider(name)
}

// InferProviderForModel maps a model selector or namespace to a provider. It
// follows the legacy order: exact default model match, provider/model
// namespace, then defaultProvider.
func (r *Registry) InferProviderForModel(model string) string {
	if r == nil {
		return ""
	}
	m := strings.TrimSpace(model)
	for _, name := range sortedKeys(r.Providers) {
		if r.Providers[name].Model == m {
			return name
		}
	}
	if slash := strings.IndexByte(m, '/'); slash > 0 {
		namespace := strings.ToLower(strings.TrimSpace(m[:slash]))
		if canonical, err := r.resolveProviderName(namespace); err == nil {
			return canonical
		}
	}
	if canonical, err := r.resolveProviderName(r.DefaultProvider); err == nil {
		return canonical
	}
	return r.DefaultProvider
}

// InferProviderForModel is the package-level form of Registry.InferProviderForModel.
func InferProviderForModel(r *Registry, model string) string {
	return r.InferProviderForModel(model)
}

// Capabilities returns the effective, validated capability declaration for a
// provider.
func (r *Registry) Capabilities(providerName string) (Capabilities, error) {
	rp, err := r.ValidateProvider(providerName)
	if err != nil {
		return Capabilities{}, err
	}
	if rp.Provider.Capabilities != nil {
		return cloneCapabilities(*rp.Provider.Capabilities), nil
	}
	return cloneCapabilities(rp.Harness.Capabilities), nil
}

// Discovery is the injected environment, profile, and zero-token probe source
// used by candidate selection. Implementations must never expose credential
// values.
type Discovery interface {
	HasEnv(name string) bool
	HomeDir() (string, error)
	Exists(path string) bool
	ProfileHasAuth(path, key string) bool
	Probe(ctx context.Context, request ProbeRequest) ProbeResult
}

// ProbeRequest describes a zero-token credential check for injected discovery.
type ProbeRequest struct {
	Provider string
	Model    string
	Probe    AuthProbe
}

// ProbeResult is the secret-free outcome of a credential probe.
type ProbeResult struct {
	OK     bool
	Reason string
}

// CheckOptions controls profile-auth lookup. The zero value matches the
// legacy default: runner profiles are allowed and fresh OpenCode isolation is
// not assumed.
type CheckOptions struct {
	DisableProfileAuth bool
	FreshOpenCode      bool
}

// CandidateAttempt records one candidate validation or usability check.
type CandidateAttempt struct {
	Provider string `json:"provider"`
	Harness  string `json:"harness"`
	Model    string `json:"model"`
	OK       bool   `json:"ok"`
	Reason   string `json:"reason"`
}

// Selection is the resolved provider, harness, model, and provenance.
type Selection struct {
	Provider     string             `json:"provider"`
	Harness      string             `json:"harness"`
	Model        string             `json:"model"`
	Effort       string             `json:"effort,omitempty"`
	Source       string             `json:"source"`
	FallbackUsed bool               `json:"fallbackUsed"`
	Attempts     []CandidateAttempt `json:"attempts"`
}

// ResolveInput carries explicit CLI settings and repository/config variables.
// Explicit wins over Repo; when neither is set the fallback list is walked.
type ResolveInput struct {
	ExplicitProvider string
	ExplicitModel    string
	RepoProvider     string
	RepoModel        string
	// ProfileProvider and ProfileModel select a review profile's primary
	// candidate. When neither explicit nor repository overrides are set, the
	// primary candidate is tried before the routing policy's fallback list and
	// is eligible for automatic fallback.
	ProfileProvider string
	ProfileModel    string
	Check           CheckOptions
}

// NoUsableProviderError reports that every fallback candidate failed.
type NoUsableProviderError struct {
	Attempts []CandidateAttempt
}

func (e *NoUsableProviderError) Error() string {
	var b strings.Builder
	b.WriteString("No usable provider/model found in fallbackList:")
	for _, attempt := range e.Attempts {
		fmt.Fprintf(&b, "\n  - %s (%s): %s", attempt.Provider, attempt.Model, attempt.Reason)
	}
	return b.String()
}

// ResolveProvider ports resolve_provider_cmd as a pure selection function.
// Explicit settings and repository/config settings never fall back.
func ResolveProvider(ctx context.Context, r *Registry, input ResolveInput, discovery Discovery) (Selection, error) {
	if r == nil {
		return Selection{}, fmt.Errorf("registry is nil")
	}
	if err := ctx.Err(); err != nil {
		return Selection{}, err
	}
	var source, rawProvider, rawModel string
	switch {
	case strings.TrimSpace(input.ExplicitProvider) != "" || strings.TrimSpace(input.ExplicitModel) != "":
		source = "explicit"
		rawProvider = input.ExplicitProvider
		rawModel = input.ExplicitModel
	case strings.TrimSpace(input.RepoProvider) != "" || strings.TrimSpace(input.RepoModel) != "":
		source = "repo_var"
		rawProvider = input.RepoProvider
		rawModel = input.RepoModel
	default:
		return resolveFallback(ctx, r, input.Check, discovery)
	}
	providerName := strings.TrimSpace(rawProvider)
	model := strings.TrimSpace(rawModel)
	if providerName == "" {
		providerName = r.InferProviderForModel(model)
	}
	rp, err := r.ValidateProvider(providerName)
	if err != nil {
		return Selection{}, err
	}
	if model == "" {
		model = rp.Provider.Model
	}
	if err := validateModelName(model); err != nil {
		return Selection{}, err
	}
	return Selection{
		Provider:     rp.Name,
		Harness:      rp.HarnessName,
		Model:        model,
		Effort:       effectiveEffort(rp.Provider),
		Source:       source,
		FallbackUsed: false,
		Attempts:     []CandidateAttempt{},
	}, nil
}

func resolveFallback(ctx context.Context, r *Registry, opts CheckOptions, discovery Discovery) (Selection, error) {
	if len(r.FallbackList) == 0 {
		return Selection{}, fmt.Errorf("No provider/model specified and fallbackList is empty.")
	}
	attempts := make([]CandidateAttempt, 0, len(r.FallbackList))
	for _, entry := range r.FallbackList {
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

func validateAndCheckCandidate(ctx context.Context, r *Registry, providerName, model string, discovery Discovery, opts CheckOptions) CandidateAttempt {
	attempt := CandidateAttempt{
		Provider: strings.ToLower(strings.TrimSpace(providerName)),
		Model:    model,
	}
	rp, err := r.ValidateProvider(providerName)
	if err != nil {
		attempt.Reason = err.Error()
		return attempt
	}
	attempt.Provider = rp.Name
	attempt.Harness = rp.HarnessName
	if attempt.Model == "" {
		attempt.Model = rp.Provider.Model
	}
	ok, reason := checkResolvedCandidate(ctx, rp, attempt.Model, discovery, opts)
	attempt.OK = ok
	attempt.Reason = reason
	return attempt
}

// CheckCandidateUsability ports check_candidate_usability using injected
// discovery. It returns a short secret-free reason.
func CheckCandidateUsability(ctx context.Context, r *Registry, providerName, model string, discovery Discovery, opts CheckOptions) (bool, string) {
	if r == nil {
		return false, "registry is nil"
	}
	rp, err := r.ValidateProvider(providerName)
	if err != nil {
		return false, err.Error()
	}
	if model == "" {
		model = rp.Provider.Model
	}
	return checkResolvedCandidate(ctx, rp, model, discovery, opts)
}

func checkResolvedCandidate(ctx context.Context, rp ResolvedProvider, model string, discovery Discovery, opts CheckOptions) (bool, string) {
	if discovery == nil {
		return false, "discovery unavailable"
	}
	p := rp.Provider
	profileAllowed := !opts.DisableProfileAuth
	if p.ProfileAuthFirst && p.ProfileAuthKey != "" && !opts.FreshOpenCode && profileAllowed {
		path := expandProfilePath(discovery, effectiveProfileAuthPath(p))
		if discovery.ProfileHasAuth(path, p.ProfileAuthKey) {
			return true, fmt.Sprintf("opencode %s auth present", p.ProfileAuthKey)
		}
	}
	for _, env := range p.CandidateEnvVars {
		if discovery.HasEnv(env) {
			return true, fmt.Sprintf("credential present (%s)", env)
		}
	}
	if p.ProbeEnvVar != "" {
		if discovery.HasEnv(p.ProbeEnvVar) {
			if p.AuthProbe == nil {
				return false, fmt.Sprintf("missing auth probe for %s", p.ProbeEnvVar)
			}
			result := discovery.Probe(ctx, ProbeRequest{Provider: rp.Name, Model: model, Probe: *p.AuthProbe})
			if result.OK {
				if result.Reason != "" {
					return true, result.Reason
				}
				return true, "credential probe succeeded"
			}
			if result.Reason != "" {
				return false, result.Reason
			}
			return false, "credential probe failed"
		}
	}
	if !p.ProfileAuthFirst && p.ProfileAuthKey != "" && !opts.FreshOpenCode && profileAllowed {
		path := expandProfilePath(discovery, effectiveProfileAuthPath(p))
		if discovery.ProfileHasAuth(path, p.ProfileAuthKey) {
			return true, fmt.Sprintf("opencode %s auth present", p.ProfileAuthKey)
		}
	}
	if p.ProfilePresenceFallback && profileAllowed {
		for _, raw := range p.ProfilePaths {
			path := expandProfilePath(discovery, raw)
			if path != "" && discovery.Exists(path) {
				return true, fmt.Sprintf("profile present (%s)", raw)
			}
		}
	}
	return false, missingCredentialReason(p)
}

func effectiveProfileAuthPath(p Provider) string {
	if p.ProfileAuthPath != "" {
		return p.ProfileAuthPath
	}
	return defaultProfileAuthPath
}

func expandProfilePath(discovery Discovery, path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := discovery.HomeDir()
		if err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(path, "~/")))
		}
	}
	return path
}

func missingCredentialReason(p Provider) string {
	var names []string
	seen := make(map[string]bool)
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	for _, env := range p.CandidateEnvVars {
		add(env)
	}
	add(p.ProbeEnvVar)
	hasProfile := p.ProfileAuthKey != "" || p.ProfilePresenceFallback
	if len(names) == 0 {
		if p.ProfileAuthKey != "" {
			return fmt.Sprintf("missing %s auth", p.ProfileAuthKey)
		}
		if p.ProfilePresenceFallback {
			return "missing profile auth"
		}
		return "missing credential"
	}
	reason := "missing " + strings.Join(names, ", ")
	if hasProfile {
		if p.ProfileAuthKey != "" {
			reason += fmt.Sprintf(" or %s auth", p.ProfileAuthKey)
		} else {
			reason += " or profile auth"
		}
	}
	return reason
}

// NextProvider ports next_provider_cmd: it returns the first fallback entry
// not excluded by "<provider>:<model>" whose provider validates and whose
// candidate credentials are usable.
func NextProvider(ctx context.Context, r *Registry, excludes []string, discovery Discovery, opts CheckOptions) (Selection, error) {
	if r == nil {
		return Selection{}, fmt.Errorf("registry is nil")
	}
	excluded := make(map[string]bool, len(excludes))
	for _, value := range excludes {
		excluded[strings.TrimSpace(value)] = true
	}
	for _, entry := range r.FallbackList {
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

func effectiveEffort(p Provider) string {
	if strings.TrimSpace(p.Effort) == "" {
		return "default"
	}
	return p.Effort
}

// OSDiscovery is the standard environment, filesystem, and zero-token probe
// discovery implementation. It never logs credential values.
type OSDiscovery struct {
	Client       *http.Client
	ProbeTimeout time.Duration
}

// NewOSDiscovery returns an OSDiscovery with a bounded default HTTP timeout.
func NewOSDiscovery() *OSDiscovery {
	return &OSDiscovery{}
}

func (d *OSDiscovery) HasEnv(name string) bool {
	value, ok := os.LookupEnv(name)
	return ok && value != ""
}

func (d *OSDiscovery) HomeDir() (string, error) {
	return os.UserHomeDir()
}

func (d *OSDiscovery) Exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func (d *OSDiscovery) ProfileHasAuth(path, key string) bool {
	if path == "" || key == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return false
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return false
	}
	raw, ok := entries[key]
	if !ok {
		return false
	}
	return strings.TrimSpace(string(raw)) != "" && strings.TrimSpace(string(raw)) != "null"
}

func (d *OSDiscovery) httpClient() *http.Client {
	if d != nil && d.Client != nil {
		return d.Client
	}
	timeout := 10 * time.Second
	if d != nil && d.ProbeTimeout > 0 {
		timeout = d.ProbeTimeout
	}
	return &http.Client{Timeout: timeout}
}

func (d *OSDiscovery) Probe(ctx context.Context, request ProbeRequest) ProbeResult {
	probe := request.Probe
	secret, ok := os.LookupEnv(probe.EnvVar)
	if !ok || secret == "" {
		return ProbeResult{Reason: "missing " + probe.EnvVar}
	}
	baseURL := probe.DefaultBaseURL
	if probe.BaseURLEnvVar != "" {
		if override, ok := os.LookupEnv(probe.BaseURLEnvVar); ok && strings.TrimSpace(override) != "" {
			baseURL = strings.TrimSpace(override)
		}
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if err := validateBaseURL(baseURL); err != nil {
		return ProbeResult{Reason: "invalid probe base URL"}
	}
	target := baseURL + "/" + strings.TrimLeft(probe.Path, "/")
	probeCtx := ctx
	var cancel context.CancelFunc
	timeout := 10 * time.Second
	if d != nil && d.ProbeTimeout > 0 {
		timeout = d.ProbeTimeout
	}
	probeCtx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(probeCtx, http.MethodGet, target, nil)
	if err != nil {
		return ProbeResult{Reason: "invalid probe request"}
	}
	httpReq.Header.Set(probe.Header, probe.Prefix+secret)
	for key, value := range probe.ExtraHeaders {
		httpReq.Header.Set(key, value)
	}
	resp, err := d.httpClient().Do(httpReq)
	if err != nil {
		if probeCtx.Err() != nil {
			return ProbeResult{Reason: "credential probe timed out"}
		}
		return ProbeResult{Reason: "credential probe request failed"}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return ProbeResult{Reason: fmt.Sprintf("credential probe failed (HTTP %d)", resp.StatusCode)}
	}
	switch probe.Kind {
	case "balance":
		if readErr != nil {
			return ProbeResult{Reason: "credential probe response unreadable"}
		}
		var payload struct {
			IsAvailable *bool `json:"is_available"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || payload.IsAvailable == nil {
			return ProbeResult{Reason: "credential probe response invalid"}
		}
		if !*payload.IsAvailable {
			return ProbeResult{Reason: "account has no available balance"}
		}
		return ProbeResult{OK: true, Reason: "credential valid (balance available)"}
	case "http_status":
		if readErr != nil && len(body) == 0 {
			return ProbeResult{Reason: "credential probe response unreadable"}
		}
		return ProbeResult{OK: true, Reason: "credential valid"}
	default:
		return ProbeResult{Reason: "unsupported credential probe"}
	}
}
