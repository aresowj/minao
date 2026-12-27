package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/aresowj/minao/internal/app"
	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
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
		{
			Name:    "findings",
			Summary: "List, annotate, transfer, and reconcile durable finding state.",
			Usage:   findingsUsage(),
			Run:     runFindings,
		},
		{
			Name:    "watch",
			Summary: "Watch local Git changes and run incremental reviews.",
			Usage:   watchUsage(),
			Run:     runWatchCommand,
		},
		{
			Name:    "hook",
			Summary: "Run review workflows for Git hooks (pre-commit).",
			Usage:   hookUsage(),
			Run:     runHook,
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
	fresh, freshSet, err := a.envBoolOptional("MINAO_FRESH_OPENCODE")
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
	if bs.allowProfileAuth, err = a.envBoolDefault("MINAO_ALLOW_PROFILE_AUTH", false); err != nil {
		return bs, err
	}
	if bs.installSkills, err = a.envBoolDefault("MINAO_INSTALL_SKILLS", false); err != nil {
		return bs, err
	}
	for harness, envName := range map[string]string{
		"claude":   "MINAO_CLAUDE_BINARY",
		"opencode": "MINAO_OPENCODE_BINARY",
		"codex":    "MINAO_CODEX_BINARY",
	} {
		if value := strings.TrimSpace(a.Getenv(envName)); value != "" {
			bs.binaries[harness] = value
		}
	}
	return bs, nil
}

func (a *App) backendFactory(cfg provider.Config, reg *provider.Registry, sel backendSelection, fix fixState, bs backendSettings) func(provider.ResolvedProvider, string) (review.Backend, error) {
	return func(rp provider.ResolvedProvider, model string) (review.Backend, error) {
		routeSel := sel
		if strings.TrimSpace(rp.Name) != "" {
			routeSel.Provider = rp.Name
		}
		if strings.TrimSpace(model) != "" {
			routeSel.Model = model
		} else if strings.TrimSpace(rp.Provider.Model) != "" {
			routeSel.Model = rp.Provider.Model
		}
		var (
			backend review.Backend
			err     error
		)
		switch {
		case a.backendResolver != nil:
			backend, err = a.backendResolver(rp, routeSel.Model)
		case injectedBackend(a.opts.Backends, rp) != nil:
			backend = injectedBackend(a.opts.Backends, rp)
		default:
			backend, err = a.buildBackend(cfg, reg, rp, routeSel, fix, bs)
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

func (a *App) backendCatalog() (*backend.Catalog, error) {
	if a.opts.BackendCatalog != nil {
		return a.opts.BackendCatalog, nil
	}
	return app.NewBackendCatalog()
}

func (a *App) backendBuildOptions(cfg provider.Config, reg *provider.Registry, sel backendSelection, fix fixState, bs backendSettings) backend.BuildOptions {
	return backend.BuildOptions{
		Config:           cfg,
		Registry:         reg,
		ProviderOverride: sel.Provider,
		ModelOverride:    sel.Model,
		LookupEnv:        a.LookupEnv,
		SourceEnv:        a.environ(),
		Home:             a.home(),
		PathEnv:          a.pathEnv(),
		TempParent:       a.opts.TempParent,
		HTTPClient:       a.opts.HTTPClient,
		Binaries:         bs.binaries,
		AllowProfileAuth: bs.allowProfileAuth,
		FreshOpenCode:    bs.freshOpenCode,
		InstallSkills:    bs.installSkills,
		FixEnabled:       fix.enabled,
		FixGrant:         fix.grant,
	}
}

func (a *App) buildBackend(cfg provider.Config, reg *provider.Registry, rp provider.ResolvedProvider, sel backendSelection, fix fixState, bs backendSettings) (review.Backend, error) {
	catalog, err := a.backendCatalog()
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "cli.backend", err)
	}
	return catalog.Build(rp, a.backendBuildOptions(cfg, reg, sel, fix, bs))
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
