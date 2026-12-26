package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/aresowj/freshayes/internal/backend/claude"
	"github.com/aresowj/freshayes/internal/backend/codex"
	"github.com/aresowj/freshayes/internal/backend/openai"
	"github.com/aresowj/freshayes/internal/backend/opencode"
	"github.com/aresowj/freshayes/internal/policy"
	"github.com/aresowj/freshayes/internal/provider"
	"github.com/aresowj/freshayes/internal/review"
)

// Handler runs one registered CLI command.
type Handler func(ctx context.Context, app *App, args []string) int

// Command is one CLI subcommand registered in a Registry.
type Command struct {
	Name    string
	Summary string
	Usage   string
	Run     Handler
}

// Registry is an explicit, concurrency-safe CLI command registry.
type Registry struct {
	mu       sync.RWMutex
	commands map[string]Command
	order    []string
}

// NewRegistry returns an empty command registry.
func NewRegistry() *Registry {
	return &Registry{commands: make(map[string]Command)}
}

// Register adds one command. Duplicate or invalid names are rejected.
func (r *Registry) Register(cmd Command) error {
	if r == nil {
		return errors.New("cli: registry is nil")
	}
	name := strings.TrimSpace(cmd.Name)
	if name == "" || strings.ContainsAny(name, " \t\r\n\x00") {
		return fmt.Errorf("cli: invalid command name %q", cmd.Name)
	}
	if cmd.Run == nil {
		return fmt.Errorf("cli: command %q has no handler", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.commands[name]; exists {
		return fmt.Errorf("cli: duplicate command %q", name)
	}
	cmd.Name = name
	r.commands[name] = cmd
	r.order = append(r.order, name)
	return nil
}

// Lookup returns a registered command.
func (r *Registry) Lookup(name string) (Command, bool) {
	if r == nil {
		return Command{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	cmd, ok := r.commands[name]
	return cmd, ok
}

// Commands returns registered commands in registration order.
func (r *Registry) Commands() []Command {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Command, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.commands[name])
	}
	return out
}

// RegisterCommands is the explicit composition function that registers all
// built-in Go CLI commands. CI bridges add their own commands to the same
// registry through Registry.Register.
func RegisterCommands(r *Registry) error {
	if r == nil {
		return errors.New("cli: registry is nil")
	}
	commands := []Command{
		{
			Name:    "review",
			Summary: "Review files, directories, stdin, local Git changes, or a pull request.",
			Usage:   reviewUsage(),
			Run:     runReview,
		},
		{
			Name:    "doctor",
			Summary: "Check provider binaries, credentials, capabilities, and optional live probes.",
			Usage:   doctorUsage(),
			Run:     runDoctor,
		},
		{
			Name:    "providers",
			Summary: "List configured providers, harnesses, models, and routing.",
			Usage:   providersUsage(),
			Run:     runProviders,
		},
		{
			Name:    "config",
			Summary: "Inspect redacted effective configuration (config show).",
			Usage:   configUsage(),
			Run:     runConfig,
		},
	}
	for _, cmd := range commands {
		if err := r.Register(cmd); err != nil {
			return err
		}
	}
	return nil
}

// DefaultRegistry returns a registry with all built-in commands registered.
func DefaultRegistry() (*Registry, error) {
	r := NewRegistry()
	if err := RegisterCommands(r); err != nil {
		return nil, err
	}
	return r, nil
}

// fixState records whether a validated guarded auto-fix grant is active for a
// review run.
type fixState struct {
	enabled bool
	grant   policy.FixGrant
}

type backendSelection struct {
	Provider         string
	Model            string
	RequestedBackend string
}

type backendSettings struct {
	freshOpenCode    bool
	allowProfileAuth bool
	installSkills    bool
	binaries         map[string]string
}

func (a *App) backendSettings() (backendSettings, error) {
	var bs backendSettings
	bs.binaries = make(map[string]string)
	fresh, freshSet, err := a.envBoolOptional("FRESHAYES_FRESH_OPENCODE")
	if err != nil {
		return bs, err
	}
	if !freshSet {
		if legacy, set, legacyErr := a.envBoolOptional("PR_REVIEW_FRESH_OPENCODE"); legacyErr != nil {
			return bs, legacyErr
		} else if set {
			fresh = legacy
		}
	}
	bs.freshOpenCode = fresh
	if bs.allowProfileAuth, err = a.envBoolDefault("FRESHAYES_ALLOW_PROFILE_AUTH", false); err != nil {
		return bs, err
	}
	if bs.installSkills, err = a.envBoolDefault("FRESHAYES_INSTALL_SKILLS", false); err != nil {
		return bs, err
	}
	for harness, envName := range map[string]string{
		"claude":   "FRESHAYES_CLAUDE_BINARY",
		"opencode": "FRESHAYES_OPENCODE_BINARY",
		"codex":    "FRESHAYES_CODEX_BINARY",
	} {
		if value := strings.TrimSpace(a.Getenv(envName)); value != "" {
			bs.binaries[harness] = value
		}
	}
	return bs, nil
}

func (a *App) backendFactory(cfg provider.Config, reg *provider.Registry, sel backendSelection, fix fixState, bs backendSettings) func(provider.ResolvedProvider) (review.Backend, error) {
	return func(rp provider.ResolvedProvider) (review.Backend, error) {
		var (
			backend review.Backend
			err     error
		)
		switch {
		case a.opts.BackendFor != nil:
			backend, err = a.opts.BackendFor(rp)
		case injectedBackend(a.opts.Backends, rp) != nil:
			backend = injectedBackend(a.opts.Backends, rp)
		default:
			backend, err = a.buildBackend(cfg, reg, rp, sel, fix, bs)
		}
		if err != nil {
			return nil, err
		}
		if backend == nil {
			return nil, review.WrapError(review.ClassUnavailable, "cli.backend",
				fmt.Errorf("no backend configured for provider %q (harness %q)", rp.Name, rp.HarnessName))
		}
		if sel.RequestedBackend != "" && backend.ID() != sel.RequestedBackend {
			return nil, review.WrapError(review.ClassUnsupported, "cli.backend",
				fmt.Errorf("requested backend %q is not available for provider %q (selected backend %q)",
					sel.RequestedBackend, rp.Name, backend.ID()))
		}
		return backend, nil
	}
}

func injectedBackend(backends map[string]review.Backend, rp provider.ResolvedProvider) review.Backend {
	if len(backends) == 0 {
		return nil
	}
	for _, key := range []string{rp.Name, rp.HarnessName} {
		if backend := backends[key]; backend != nil {
			return backend
		}
	}
	return nil
}

func (a *App) buildBackend(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, sel backendSelection, fix fixState, bs backendSettings) (review.Backend, error) {
	credEnv := providerDeclaredEnvNames(rp.Provider)
	creds := make(map[string]string)
	for _, name := range credEnv {
		if value, ok := a.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
			creds[name] = value
		}
	}
	home := a.home()
	pathEnv := a.pathEnv()
	source := a.environ()
	harness := rp.HarnessName
	binaryFor := func(fallback string) string {
		if value := bs.binaries[harness]; value != "" {
			return value
		}
		return fallback
	}

	switch {
	case harness == "claude" || rp.Harness.InvokeMode == "claude-builtin-review":
		opts := claude.Options{
			Binary:            binaryFor(rp.Harness.Binary),
			Home:              home,
			TempParent:        a.opts.TempParent,
			SourceEnv:         source,
			PathEnv:           pathEnv,
			Credentials:       creds,
			AllowProfileAuth:  bs.allowProfileAuth,
			MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
			MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
		}
		if fix.enabled {
			opts.FixPolicy = claude.FixPolicy{
				Allowed:  true,
				Verified: true,
				HeadRef:  fix.grant.HeadRef,
				BaseRef:  fix.grant.BaseRef,
				HeadOID:  fix.grant.HeadOID,
			}
		}
		backend, err := claude.New(opts)
		if err != nil {
			return nil, err
		}
		return backend, nil

	case harness == "opencode" || rp.Harness.InvokeMode == "opencode-run":
		oc := opencode.Config{
			ID:                rp.HarnessName,
			Binary:            binaryFor(rp.Harness.Binary),
			Home:              home,
			PathEnv:           pathEnv,
			Source:            source,
			Credentials:       creds,
			TempParent:        a.opts.TempParent,
			Fresh:             bs.freshOpenCode,
			InstallNpmPackage: rp.Harness.InstallNpmPackage,
			InstallNpmVersion: rp.Harness.InstallNpmVersion,
			MaxSteps:          rp.Harness.MaxSteps,
			AutoFix:           fix.enabled,
			TimeoutSeconds:    rp.Harness.TimeoutSeconds,
			MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
		}
		if len(cfg.Settings.ModelOptions) > 0 {
			oc.ModelOptions = cfg.Settings.ModelOptions
		}
		if bs.installSkills {
			manifest, err := provider.DefaultSkills()
			if err != nil {
				return nil, review.WrapError(review.ClassInvalidRequest, "cli.backend", err)
			}
			oc.Skills = opencode.SkillManifest{Schema: manifest.Schema, Version: manifest.Version}
			for _, skill := range manifest.Skills {
				oc.Skills.Skills = append(oc.Skills.Skills, opencode.Skill{
					Name: skill.Name, Repo: skill.Repo, Commit: skill.Commit,
					Path: skill.Path, Entrypoint: skill.Entrypoint, Description: skill.Description,
				})
			}
			oc.InstallSkills = true
		}
		backend, err := opencode.New(oc)
		if err != nil {
			return nil, err
		}
		return backend, nil

	case harness == "codex" || rp.Harness.InvokeMode == "codex-exec":
		authNames := append([]string(nil), credEnv...)
		if len(authNames) == 0 {
			authNames = append(authNames, codex.DefaultAuthEnvNames...)
		}
		opts := codex.Options{
			ID:         rp.HarnessName,
			Binary:     binaryFor(rp.Harness.Binary),
			Home:       home,
			PathEnv:    pathEnv,
			Source:     source,
			TempParent: a.opts.TempParent,
			Auth: codex.AuthOptions{
				EnvNames:        authNames,
				UseProfile:      bs.allowProfileAuth,
				SourceCodexHome: filepath.Join(home, ".codex"),
			},
			MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
			MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
		}
		backend, err := codex.New(opts)
		if err != nil {
			return nil, err
		}
		return backend, nil

	case rp.Harness.Kind == "http" || rp.Harness.InvokeMode == "openai-http":
		model := modelForProvider(reg, rp, sel.Provider, sel.Model)
		apiKeyEnv := ""
		for _, name := range []string{rp.Provider.ProbeEnvVar} {
			if name != "" {
				apiKeyEnv = name
				break
			}
		}
		if apiKeyEnv == "" {
			for _, name := range rp.Provider.AuthEnvVars {
				if name != "" {
					apiKeyEnv = name
					break
				}
			}
		}
		if apiKeyEnv == "" {
			for _, name := range rp.Provider.CandidateEnvVars {
				if name != "" {
					apiKeyEnv = name
					break
				}
			}
		}
		backend, err := openai.New(openai.Config{
			ID:                rp.HarnessName,
			BaseURL:           rp.Provider.BaseURL,
			Model:             model,
			APIKeyEnv:         apiKeyEnv,
			MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
			MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
			HTTPClient:        a.opts.HTTPClient,
		})
		if err != nil {
			return nil, err
		}
		return backend, nil
	}
	return nil, review.WrapError(review.ClassUnsupported, "cli.backend",
		fmt.Errorf("unsupported harness %q for provider %q", rp.HarnessName, rp.Name))
}

func providerDeclaredEnvNames(p provider.Provider) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(p.AuthEnvVars)+len(p.CandidateEnvVars)+1)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, name := range p.AuthEnvVars {
		add(name)
	}
	for _, name := range p.CandidateEnvVars {
		add(name)
	}
	add(p.ProbeEnvVar)
	return out
}

func modelForProvider(reg *provider.Registry, rp provider.ResolvedProvider, providerOverride, modelOverride string) string {
	if modelOverride == "" {
		return rp.Provider.Model
	}
	if providerOverride != "" {
		if canonical, err := reg.ResolveProviderName(providerOverride); err == nil && canonical == rp.Name {
			return modelOverride
		}
		return rp.Provider.Model
	}
	if reg.InferProviderForModel(modelOverride) == rp.Name {
		return modelOverride
	}
	return rp.Provider.Model
}

func sortedProviderNames(reg *provider.Registry) []string {
	if reg == nil {
		return nil
	}
	names := make([]string, 0, len(reg.Providers))
	for name := range reg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
