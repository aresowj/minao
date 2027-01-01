package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/aresowj/minao/internal/brand"
	"github.com/aresowj/minao/internal/engine"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
	"github.com/aresowj/minao/internal/rules"
	rt "github.com/aresowj/minao/internal/runtime"
)

// Exit codes exposed by the CLI contract.
const (
	// ExitSuccess is a clean/non-blocking completed review or explicit skip.
	ExitSuccess = 0
	// ExitBlocking is a completed blocking (changes_requested) verdict.
	ExitBlocking = 1
	// ExitInvalid is invalid flags, configuration, or request input.
	ExitInvalid = 2
	// ExitExecution is an execution, integration, publication, timeout, or
	// cancellation failure.
	ExitExecution = 3
	// ExitUnavailable is an unavailable provider, backend, binary, auth, or
	// capability.
	ExitUnavailable = 4
)

// App owns CLI dependencies and dispatches commands from its Registry.
type App struct {
	opts            Options
	registry        *Registry
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
	env             []string
	workDir         string
	backendResolver engine.BackendResolver
}

// NewApp constructs an App with explicit dependencies. registry may be nil to
// use DefaultRegistry.
func NewApp(opts Options, registry *Registry) (*App, error) {
	if registry == nil {
		var err error
		registry, err = DefaultRegistry()
		if err != nil {
			return nil, err
		}
	}
	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	env := opts.Environ
	if env == nil {
		env = os.Environ()
	}
	envCopy := make([]string, len(env))
	copy(envCopy, env)
	env = envCopy
	workDir := opts.WorkDir
	if strings.TrimSpace(workDir) == "" {
		if cwd, err := os.Getwd(); err == nil {
			workDir = cwd
		} else {
			workDir = "."
		}
	}
	backendResolver, err := engine.NormalizeBackendResolver(opts.BackendFor)
	if err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "cli.options", err)
	}
	return &App{
		opts:            opts,
		registry:        registry,
		stdin:           stdin,
		stdout:          stdout,
		stderr:          stderr,
		env:             env,
		workDir:         workDir,
		backendResolver: backendResolver,
	}, nil
}

// Run executes the CLI with explicit streams and default options.
func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	app, err := NewApp(Options{Stdin: stdin, Stdout: stdout, Stderr: stderr}, nil)
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.Name, err)
		return ExitInvalid
	}
	return app.Run(ctx, args)
}

// Execute runs the CLI with injected dependencies and a custom registry.
func Execute(ctx context.Context, args []string, opts Options, registry *Registry) int {
	app, err := NewApp(opts, registry)
	if err != nil {
		stderr := opts.Stderr
		if stderr == nil {
			stderr = os.Stderr
		}
		fmt.Fprintf(stderr, "%s: %v\n", brand.Name, err)
		return ExitInvalid
	}
	return app.Run(ctx, args)
}

// Run dispatches one CLI invocation.
func (a *App) Run(ctx context.Context, args []string) int {
	if a == nil {
		return ExitInvalid
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(args) == 0 {
		a.printRootHelp()
		return ExitSuccess
	}
	switch args[0] {
	case "--help", "-h", "help":
		if len(args) > 1 && args[0] == "help" {
			cmd, ok := a.registry.Lookup(args[1])
			if !ok {
				a.fail(fmt.Errorf("unknown command %q", args[1]))
				return ExitInvalid
			}
			a.printCommandHelp(cmd)
			return ExitSuccess
		}
		if len(args) > 1 && args[0] != "help" {
			a.fail(fmt.Errorf("unexpected argument %q after %s", args[1], args[0]))
			return ExitInvalid
		}
		a.printRootHelp()
		return ExitSuccess
	case "--version", "-version", "version":
		if len(args) > 1 {
			a.fail(fmt.Errorf("unexpected argument %q after %s", args[1], args[0]))
			return ExitInvalid
		}
		a.printVersion()
		return ExitSuccess
	}
	if strings.HasPrefix(args[0], "-") {
		a.fail(fmt.Errorf("unknown global flag %q", args[0]))
		return ExitInvalid
	}
	cmd, ok := a.registry.Lookup(args[0])
	if !ok {
		a.fail(fmt.Errorf("unknown command %q (run %s --help)", args[0], brand.Name))
		return ExitInvalid
	}
	return cmd.Run(ctx, a, args[1:])
}

func (a *App) printVersion() {
	fmt.Fprintf(a.stdout, "%s %s\n", brand.Name, a.version())
}

func (a *App) version() string {
	if strings.TrimSpace(a.opts.Version) != "" {
		return strings.TrimSpace(a.opts.Version)
	}
	return Version
}

func (a *App) printRootHelp() {
	var b strings.Builder
	fmt.Fprintf(&b, "%s — %s\n\n", brand.DisplayName, brand.Tagline)
	fmt.Fprintf(&b, "Usage:\n  %s <command> [flags]\n\n", brand.Name)
	b.WriteString("Commands:\n")
	if a.registry != nil {
		for _, cmd := range a.registry.Commands() {
			fmt.Fprintf(&b, "  %-10s %s\n", cmd.Name, cmd.Summary)
		}
	}
	b.WriteString("\nGlobal flags:\n")
	b.WriteString("  --help, -h     Show help\n")
	b.WriteString("  --version      Show version\n")
	b.WriteString("\nRun 'minao help <command>' for command details.\n")
	io.WriteString(a.stdout, b.String())
}

func (a *App) printCommandHelp(cmd Command) {
	usage := strings.TrimSpace(cmd.Usage)
	if usage == "" {
		fmt.Fprintf(a.stdout, "Usage: %s %s\n", brand.Name, cmd.Name)
		return
	}
	if !strings.HasSuffix(usage, "\n") {
		usage += "\n"
	}
	io.WriteString(a.stdout, usage)
}

// Stdin returns the configured standard input.
func (a *App) Stdin() io.Reader { return a.stdin }

// Stdout returns the configured standard output.
func (a *App) Stdout() io.Writer { return a.stdout }

// Stderr returns the configured standard error.
func (a *App) Stderr() io.Writer { return a.stderr }

// Environ returns a copy of the configured environment slice.
func (a *App) Environ() []string {
	env := make([]string, len(a.env))
	copy(env, a.env)
	return env
}

// environ returns the internal environment slice for read-only lookups.
func (a *App) environ() []string { return a.env }

// LookupEnv returns an environment value from the configured environment.
func (a *App) LookupEnv(name string) (string, bool) {
	for i := len(a.env) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(a.env[i], "=")
		if ok && key == name {
			return value, true
		}
	}
	return "", false
}

// Getenv returns an environment value or the empty string.
func (a *App) Getenv(name string) string {
	value, _ := a.LookupEnv(name)
	return value
}

func (a *App) firstEnv(names ...string) string {
	for _, name := range names {
		if value, ok := a.LookupEnv(name); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// WorkDir returns the working/repository directory for local review sources.
func (a *App) WorkDir() string { return a.workDir }

// Discovery returns the injected provider discovery implementation.
func (a *App) Discovery() provider.Discovery {
	if a.opts.Discovery != nil {
		return a.opts.Discovery
	}
	return provider.NewOSDiscovery()
}

func (a *App) home() string {
	if value := strings.TrimSpace(a.opts.Home); value != "" {
		return value
	}
	if value, ok := a.LookupEnv("HOME"); ok && strings.TrimSpace(value) != "" {
		return value
	}
	if value, err := os.UserHomeDir(); err == nil {
		return value
	}
	return ""
}

func (a *App) pathEnv() string {
	if a.opts.PathEnv != "" {
		return a.opts.PathEnv
	}
	if value, ok := a.LookupEnv("PATH"); ok {
		return value
	}
	return os.Getenv("PATH")
}

func (a *App) fail(err error) {
	if err == nil {
		return
	}
	redactor := rt.NewRedactor()
	message := redactor.Redact(err.Error())
	message = strings.ReplaceAll(message, "\r\n", " ")
	message = strings.ReplaceAll(message, "\n", " ")
	if len(message) > 2000 {
		message = message[:1997] + "..."
	}
	fmt.Fprintf(a.stderr, "%s: %s\n", brand.Name, message)
}

func (a *App) envBoolOptional(name string) (value bool, set bool, err error) {
	raw, ok := a.LookupEnv(name)
	if !ok {
		return false, false, nil
	}
	parsed, err := parseEnvBool(name, raw)
	if err != nil {
		return false, true, err
	}
	return parsed, true, nil
}

func (a *App) envBoolDefault(name string, fallback bool) (bool, error) {
	value, set, err := a.envBoolOptional(name)
	if err != nil || !set {
		return fallback, err
	}
	return value, nil
}

func parseEnvBool(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "0", "false", "no", "off":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	default:
		return false, fmt.Errorf("environment variable %s must be a boolean", name)
	}
}

// loadConfig loads trusted configuration with explicit CLI settings taking
// precedence until one layer below environment overrides and config files.
func (a *App) loadConfig(explicit provider.Settings) (provider.Config, error) {
	if a.opts.Config != nil {
		cfg := *a.opts.Config
		if a.opts.Registry != nil {
			cfg.Registry = a.opts.Registry.Clone()
		} else if cfg.Registry != nil {
			cfg.Registry = cfg.Registry.Clone()
		}
		if cfg.Registry == nil {
			reg, err := provider.DefaultRegistry()
			if err != nil {
				return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
			}
			cfg.Registry = reg
		}
		cfg.Sources = append([]string(nil), cfg.Sources...)
		applied, err := cfg.ApplyExplicit(explicit)
		if err != nil {
			return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
		}
		return applied, nil
	}
	if len(explicit.ModelOptions) == 0 {
		if raw := a.firstEnv("MINAO_MODEL_OPTIONS", "PR_REVIEW_MODEL_OPTIONS"); raw != "" {
			options, err := provider.ParseModelOptions(raw)
			if err != nil {
				return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
			}
			explicit.ModelOptions = options
		}
	}
	// CLI provider/model flags form an explicit pair layer: if either is set,
	// lower-precedence environment provider/model values are ignored rather
	// than combined into a mixed pair. Effort is a separate field.
	if strings.TrimSpace(explicit.Provider) == "" && strings.TrimSpace(explicit.Model) == "" {
		explicit.Provider = a.firstEnv("MINAO_PROVIDER", "PR_REVIEW_PROVIDER")
		explicit.Model = a.firstEnv("MINAO_MODEL", "PR_REVIEW_MODEL")
	}
	if strings.TrimSpace(explicit.Effort) == "" {
		explicit.Effort = a.Getenv("MINAO_EFFORT")
	}
	trustProject, err := a.envBoolDefault("MINAO_TRUST_PROJECT_CONFIG", a.opts.TrustProjectConfig)
	if err != nil {
		return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
	}
	ci, err := a.envBoolDefault("MINAO_CI", a.opts.CI)
	if err != nil {
		return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
	}
	configDir := a.opts.ConfigDir
	if strings.TrimSpace(configDir) == "" {
		configDir = strings.TrimSpace(a.Getenv("MINAO_CONFIG_DIR"))
	}
	projectRoot := a.opts.ProjectRoot
	if strings.TrimSpace(projectRoot) == "" {
		projectRoot = a.workDir
	}
	trustedRoot := a.opts.TrustedRoot
	if strings.TrimSpace(trustedRoot) == "" {
		trustedRoot = strings.TrimSpace(a.Getenv("MINAO_TRUSTED_ROOT"))
	}
	cfg, err := provider.Load(provider.LoadOptions{
		ProjectRoot:        projectRoot,
		TrustedRoot:        trustedRoot,
		TrustProjectConfig: trustProject,
		CI:                 ci,
		ConfigDir:          configDir,
		Explicit:           explicit,
	})
	if err != nil {
		return provider.Config{}, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
	}
	if a.opts.Registry != nil {
		cfg.Registry = a.opts.Registry.Clone()
	}
	return cfg, nil
}

func effectiveRegistry(cfg provider.Config) (*provider.Registry, error) {
	reg := cfg.Registry
	if reg == nil {
		var err error
		reg, err = provider.DefaultRegistry()
		if err != nil {
			return nil, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
		}
	} else {
		reg = reg.Clone()
	}
	if effort := strings.TrimSpace(cfg.Settings.Effort); effort != "" {
		for name, entry := range reg.Providers {
			entry.Effort = effort
			reg.Providers[name] = entry
		}
	}
	if err := reg.Validate(); err != nil {
		return nil, review.WrapError(review.ClassInvalidRequest, "cli.config", err)
	}
	return reg, nil
}

func exitForError(err error) int {
	if err == nil {
		return ExitSuccess
	}
	switch review.ErrorClassOf(err) {
	case review.ClassInvalidRequest:
		return ExitInvalid
	case review.ClassUnsupported, review.ClassUnavailable:
		return ExitUnavailable
	default:
		return ExitExecution
	}
}

func runDoctor(ctx context.Context, app *App, args []string) int {
	opts, err := parseDoctorArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), doctorUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	bs, err := app.backendSettings()
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	bs.allowProfileAuth = opts.UseProfileAuth
	cfg, err := app.loadConfig(provider.Settings{})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	reg, err := effectiveRegistry(cfg)
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	eng, err := engine.New(engine.Options{
		Registry:    reg,
		Discovery:   app.Discovery(),
		BackendFor:  app.backendFactory(cfg, reg, backendSelection{Provider: opts.Provider, Model: opts.Model}, fixState{}, bs),
		Diagnostics: app.Stderr(),
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	report, err := eng.Doctor(ctx, engine.DoctorOptions{
		Provider:       opts.Provider,
		ModelOverride:  opts.Model,
		EffortOverride: opts.Effort,
		DiscoveryOnly:  opts.DiscoveryOnly,
		Timeout:        opts.Timeout,
		ProjectRoot:    opts.ProjectRoot,
		Home:           app.home(),
		PathEnv:        app.pathEnv(),
		Check:          provider.CheckOptions{FreshOpenCode: bs.freshOpenCode, DisableProfileAuth: !bs.allowProfileAuth},
	})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	if opts.Format == output.FormatJSON {
		data, marshalErr := json.MarshalIndent(report, "", "  ")
		if marshalErr != nil {
			app.fail(marshalErr)
			return ExitExecution
		}
		io.WriteString(app.Stdout(), string(data)+"\n")
	} else {
		renderDoctorMarkdown(app.Stdout(), report)
	}
	if !report.OK() {
		return ExitUnavailable
	}
	return ExitSuccess
}

func renderDoctorMarkdown(w io.Writer, report engine.DoctorReport) {
	fmt.Fprintln(w, "| Provider | Harness | Binary | Model | Effort | Auth | Probe |")
	fmt.Fprintln(w, "| --- | --- | --- | --- | --- | --- | --- |")
	for _, entry := range report.Providers {
		fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %s | %s |\n",
			markdownCell(entry.Provider), markdownCell(entry.Harness), markdownCell(entry.BinaryStatus),
			markdownCell(entry.Model), markdownCell(entry.Effort), markdownCell(entry.AuthStatus),
			markdownCell(entry.ProbeStatus))
	}
}

func markdownCell(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

type providerInfo struct {
	Name         string              `json:"name"`
	DisplayName  string              `json:"display_name,omitempty"`
	Harness      string              `json:"harness"`
	Model        string              `json:"model"`
	Effort       string              `json:"effort,omitempty"`
	OpenWeight   bool                `json:"open_weight"`
	ManualOnly   bool                `json:"manual_only,omitempty"`
	Default      bool                `json:"default,omitempty"`
	AuthEnvVars  []string            `json:"auth_env_vars,omitempty"`
	Capabilities review.Capabilities `json:"capabilities"`
}

type providersOutput struct {
	DefaultProvider string                   `json:"default_provider"`
	Fallback        []provider.FallbackEntry `json:"fallback"`
	Aliases         map[string]string        `json:"aliases,omitempty"`
	Providers       []providerInfo           `json:"providers"`
}

func runProviders(ctx context.Context, app *App, args []string) int {
	opts, err := parseProvidersArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), providersUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	cfg, err := app.loadConfig(provider.Settings{})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	reg, err := effectiveRegistry(cfg)
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	out := providersOutput{
		DefaultProvider: reg.DefaultProvider,
		Fallback:        append([]provider.FallbackEntry(nil), reg.FallbackList...),
		Aliases:         cloneStringMap(reg.Aliases),
	}
	for _, name := range sortedProviderNames(reg) {
		rp, err := reg.ValidateProvider(name)
		if err != nil {
			app.fail(err)
			return exitForError(err)
		}
		caps := review.Capabilities{}
		if rp.Provider.Capabilities != nil {
			caps = *rp.Provider.Capabilities
		} else {
			caps = rp.Harness.Capabilities
		}
		effort := rp.Provider.Effort
		if effort == "" {
			effort = "default"
		}
		out.Providers = append(out.Providers, providerInfo{
			Name:         name,
			DisplayName:  rp.Provider.DisplayName,
			Harness:      rp.HarnessName,
			Model:        rp.Provider.Model,
			Effort:       effort,
			OpenWeight:   rp.Provider.OpenWeight,
			ManualOnly:   rp.Provider.ManualOnly,
			Default:      name == reg.DefaultProvider,
			AuthEnvVars:  append([]string(nil), rp.Provider.AuthEnvVars...),
			Capabilities: caps,
		})
	}
	if opts.Format == output.FormatJSON {
		data, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		io.WriteString(app.Stdout(), string(data)+"\n")
		return ExitSuccess
	}
	fmt.Fprintf(app.Stdout(), "Default provider: %s\n\n", reg.DefaultProvider)
	fmt.Fprintln(app.Stdout(), "| Provider | Harness | Model | Effort | Flags |")
	fmt.Fprintln(app.Stdout(), "| --- | --- | --- | --- | --- |")
	for _, entry := range out.Providers {
		flags := make([]string, 0, 3)
		if entry.Default {
			flags = append(flags, "default")
		}
		if entry.ManualOnly {
			flags = append(flags, "manual-only")
		}
		if entry.OpenWeight {
			flags = append(flags, "open-weight")
		}
		fmt.Fprintf(app.Stdout(), "| %s | %s | %s | %s | %s |\n",
			markdownCell(entry.Name), markdownCell(entry.Harness), markdownCell(entry.Model),
			markdownCell(entry.Effort), markdownCell(strings.Join(flags, ", ")))
	}
	fmt.Fprintln(app.Stdout(), "\nFallback order:")
	for _, entry := range reg.FallbackList {
		fmt.Fprintf(app.Stdout(), "- %s (%s)\n", entry.Provider, entry.Model)
	}
	return ExitSuccess
}

func runConfig(ctx context.Context, app *App, args []string) int {
	opts, err := parseConfigArgs(args)
	if errors.Is(err, errHelpRequested) {
		fmt.Fprint(app.Stdout(), configUsage())
		return ExitSuccess
	}
	if err != nil {
		app.fail(err)
		return ExitInvalid
	}
	cfg, err := app.loadConfig(provider.Settings{})
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	reg := cfg.Registry
	if reg == nil {
		reg, err = provider.DefaultRegistry()
		if err != nil {
			app.fail(err)
			return exitForError(err)
		}
		cfg.Registry = reg
	}
	profile, err := cfg.ActiveProfile()
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	policy, err := cfg.RoutingPolicy()
	if err != nil {
		app.fail(err)
		return exitForError(err)
	}
	profileName := strings.TrimSpace(cfg.Settings.Profile)
	profileView := map[string]any{
		"name":               profileName,
		"configured":         profile != nil,
		"provider":           "",
		"model":              "",
		"effort":             "",
		"focusConfigured":    false,
		"criteriaConfigured": false,
	}
	if profile != nil {
		profileView["provider"] = profile.Provider
		profileView["model"] = profile.Model
		profileView["effort"] = profile.Effort
		profileView["focusConfigured"] = strings.TrimSpace(profile.Focus) != ""
		profileView["criteriaConfigured"] = strings.TrimSpace(profile.Criteria) != ""
	}
	effectivePathRules := rules.Clone(cfg.PathRules)
	pathRuleViews := make([]any, 0, len(effectivePathRules))
	for _, rule := range effectivePathRules {
		pathRuleViews = append(pathRuleViews, map[string]any{
			"id":                rule.ID,
			"paths":             append([]string(nil), rule.Paths...),
			"excludePaths":      append([]string(nil), rule.ExcludePaths...),
			"instructionsBytes": len(rule.Instructions),
		})
	}
	routing := make([]any, 0, len(policy.FallbackList)+1)
	repoProvider, repoModel := cfg.RepoOverride()
	if repoProvider != "" || repoModel != "" {
		displayProvider, displayModel := repoProvider, repoModel
		if displayProvider == "" && displayModel != "" {
			displayProvider = reg.InferProviderForModel(displayModel)
		}
		if displayProvider != "" && displayModel == "" {
			if rp, validateErr := reg.ValidateProvider(displayProvider); validateErr == nil {
				displayModel = rp.Provider.Model
			}
		}
		routing = append(routing, map[string]any{
			"provider": displayProvider,
			"model":    displayModel,
			"source":   "primary",
		})
	} else {
		if profile != nil && (strings.TrimSpace(profile.Provider) != "" || strings.TrimSpace(profile.Model) != "") {
			routing = append(routing, map[string]any{
				"provider": profile.Provider,
				"model":    profile.Model,
				"source":   "primary",
			})
		}
		for _, entry := range policy.FallbackList {
			routing = append(routing, map[string]any{
				"provider": entry.Provider,
				"model":    entry.Model,
				"source":   "fallback",
			})
		}
	}
	limits := map[string]any{
		"maxAttempts":           policy.MaxAttempts,
		"attemptTimeoutSeconds": policy.AttemptTimeoutSeconds,
		"totalBudgetSeconds":    policy.TotalBudgetSeconds,
	}
	redactor := rt.NewRedactor()
	view := map[string]any{
		"sources": append([]string(nil), cfg.Sources...),
		"settings": map[string]any{
			"profile":      profileName,
			"provider":     cfg.Settings.Provider,
			"model":        cfg.Settings.Model,
			"effort":       cfg.Settings.Effort,
			"modelOptions": toPlainValue(cfg.Settings.ModelOptions),
		},
		"input": map[string]any{
			"exclusions":       append([]string(nil), cfg.Exclusions...),
			"includeUntracked": cfg.IncludeUntrackedEnabled(),
		},
		"profile":     profileView,
		"pathRules":   pathRuleViews,
		"routing":     routing,
		"limits":      limits,
		"publication": map[string]any{"approval": cfg.Publication.Approval},
		"registry": map[string]any{
			"defaultProvider": reg.DefaultProvider,
			"fallbackList":    reg.FallbackList,
			"aliases":         reg.Aliases,
			"providers":       redactedProviderMap(reg),
		},
	}
	if redacted, ok := redactValue(view, redactor).(map[string]any); ok {
		view = redacted
	}
	if opts.Format == output.FormatJSON {
		data, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			app.fail(err)
			return ExitExecution
		}
		io.WriteString(app.Stdout(), string(data)+"\n")
		return ExitSuccess
	}
	fmt.Fprintf(app.Stdout(), "# %s configuration\n\n", brand.DisplayName)
	fmt.Fprintf(app.Stdout(), "- Sources: %s\n", strings.Join(cfg.Sources, ", "))
	fmt.Fprintf(app.Stdout(), "- Profile: %s\n", nonEmptyOr(profileName, "(none)"))
	fmt.Fprintf(app.Stdout(), "- Provider: %s\n", nonEmptyOr(cfg.Settings.Provider, "(default routing)"))
	fmt.Fprintf(app.Stdout(), "- Model: %s\n", nonEmptyOr(cfg.Settings.Model, "(provider default)"))
	fmt.Fprintf(app.Stdout(), "- Effort: %s\n", nonEmptyOr(cfg.Settings.Effort, "(provider default)"))
	fmt.Fprintf(app.Stdout(), "- Include untracked: %t\n", cfg.IncludeUntrackedEnabled())
	fmt.Fprintf(app.Stdout(), "- Trusted exclusions: %d\n", len(cfg.Exclusions))
	fmt.Fprintf(app.Stdout(), "- Publication approval: %s\n", nonEmptyOr(cfg.Publication.Approval, provider.PublicationApprovalAdvisory))
	fmt.Fprintf(app.Stdout(), "\n## Effective Routing\n\n")
	if len(routing) == 0 {
		fmt.Fprintln(app.Stdout(), "- (none)")
	}
	for _, entry := range routing {
		row, _ := entry.(map[string]any)
		fmt.Fprintf(app.Stdout(), "- %s (%s) — %v\n", markdownCell(fmt.Sprint(row["provider"])), markdownCell(fmt.Sprint(row["model"])), row["source"])
	}
	fmt.Fprintf(app.Stdout(), "\n## Effective Limits\n\n")
	fmt.Fprintf(app.Stdout(), "- Max attempts: %d\n", policy.MaxAttempts)
	fmt.Fprintf(app.Stdout(), "- Attempt timeout seconds: %d\n", policy.AttemptTimeoutSeconds)
	fmt.Fprintf(app.Stdout(), "- Total budget seconds: %d\n", policy.TotalBudgetSeconds)
	fmt.Fprintf(app.Stdout(), "\n## Path Rules\n\n")
	if len(effectivePathRules) == 0 {
		fmt.Fprintln(app.Stdout(), "- (none)")
	}
	for _, rule := range effectivePathRules {
		fmt.Fprintf(app.Stdout(), "- `%s` — paths: %s", markdownCell(rule.ID), markdownCell(strings.Join(rule.Paths, ", ")))
		if len(rule.ExcludePaths) > 0 {
			fmt.Fprintf(app.Stdout(), "; excluded: %s", markdownCell(strings.Join(rule.ExcludePaths, ", ")))
		}
		fmt.Fprintf(app.Stdout(), " (%d instruction bytes)\n", len(rule.Instructions))
	}
	fmt.Fprintf(app.Stdout(), "\n## Providers\n\n")
	for _, name := range sortedProviderNames(reg) {
		rp, err := reg.ValidateProvider(name)
		if err != nil {
			continue
		}
		fmt.Fprintf(app.Stdout(), "- `%s` — harness `%s`, model `%s`\n", name, rp.HarnessName, rp.Provider.Model)
	}
	return ExitSuccess
}

func toPlainValue(value any) any {
	if value == nil {
		return nil
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var plain any
	if err := json.Unmarshal(data, &plain); err != nil {
		return nil
	}
	return plain
}

func redactedProviderMap(reg *provider.Registry) map[string]any {
	out := make(map[string]any, len(reg.Providers))
	for name, p := range reg.Providers {
		entry := map[string]any{
			"displayName":  p.DisplayName,
			"harness":      p.Harness,
			"model":        p.Model,
			"effort":       p.Effort,
			"openWeight":   p.OpenWeight,
			"manualOnly":   p.ManualOnly,
			"authEnvVars":  p.AuthEnvVars,
			"profilePaths": p.ProfilePaths,
		}
		if p.BaseURL != "" {
			entry["baseURL"] = p.BaseURL
		}
		if p.Capabilities != nil {
			entry["capabilities"] = *p.Capabilities
		}
		out[name] = entry
	}
	return out
}

var secretViewKeyPattern = regexp.MustCompile(`(?i)^(api[-_]?key|x[-_]?api[-_]?key|key|access[-_]?key|secret[-_]?(?:access[-_]?)?key|auth[-_]?token|bearer[-_]?token|id[-_]?token|session[-_]?token|access[-_]?token|refresh[-_]?token|token|secret|client[-_]?secret|api[-_]?secret|password|passwd|passphrase|auth|authorization|cookie|set[-_]?cookie|credentials?)$`)

func redactValue(value any, redactor *rt.Redactor) any {
	switch typed := value.(type) {
	case string:
		return redactor.Redact(typed)
	case []string:
		out := make([]string, len(typed))
		for i, item := range typed {
			out[i] = redactor.Redact(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactValue(item, redactor)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if secretViewKeyPattern.MatchString(key) {
				if _, ok := item.(string); ok {
					out[key] = "<redacted>"
					continue
				}
			}
			out[key] = redactValue(item, redactor)
		}
		return out
	default:
		return value
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func nonEmptyOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func reviewUsage() string {
	return `Usage:
  minao review <file|dir|-> [inputs...] [flags]
  minao review --changes [flags]
  minao review --staged [flags]
  minao review --base <rev> [flags]
  minao review --pr <number> [flags]

Review files, directories, stdin, local Git changes, or a GitHub pull request.
Flags may appear before or after positional inputs. Defaults to read-only,
nonpublishing, one selected backend.

Input flags:
  --changes            Review staged, unstaged, and untracked local changes.
  --staged             Review only the staged index.
  --base <rev>         Review changes from the merge-base with <rev> to HEAD.
  --pr <number>        Review a trusted same-repository GitHub PR head.
  --attach <path>      Attach an image (PNG/JPEG/WebP); repeatable.
  --exclude <glob>     Trusted additional path exclusion; repeatable.
  --no-untracked       Exclude untracked files from --changes (default includes).
  --include-untracked  Include untracked files from --changes.
  -                    Read review material from stdin (positional).

Review flags:
  --instructions <text>  Trusted subject-specific review intent.
  --focus <text>         Trusted emphasis for the review.
  --profile <name>       Trusted named review profile from configuration.
  --use-profile-auth     Import saved credentials into the isolated environment.
  --provider <name>      Explicit provider selection (no fallback).
  --backend <id>         Require a specific backend adapter.
  --model <id>           Explicit model selection (no fallback).
  --effort <value>       Model effort override.
  --shell-mode <mode>    Review shell policy: read-only (default), allowlist, or full.
  --allow-shell <pattern> Allow one shell command pattern; repeatable; implies allowlist.
  --format json|markdown Output format (default markdown).
  --dry-run              Print a safe preview; no model call, auth, or setup.
  --preview-files        With --dry-run, include bounded redacted material previews.
  --repo <owner/name>    Repository for --pr (default GITHUB_REPOSITORY).
  --repo-context         Opt in to bounded related repository context for Git/GitHub reviews.
  --publish              Explicitly publish the PR review and status comment.
  --approval-policy <advisory|approve> Trusted publication policy; advisory is the default and never APPROVE.
  --reviewer <@user|@org/team> Explicit human reviewer; repeatable; requires --publish.
  --fix                  Request guarded auto-fix on a validated PR target.
  --help, -h             Show this help.

Exit codes: 0 clean/nonblocking or skip, 1 blocking verdict, 2 invalid,
3 execution/integration failure, 4 unavailable capability.
`
}

func doctorUsage() string {
	return `Usage:
  minao doctor [--discovery-only] [flags]

Check provider discovery, local backend validation, and optional live probes.
Without --provider all configured providers are reported. Output contains no
credential values and performs no review or publication.

Flags:
  --use-profile-auth   Include saved credentials in discovery and isolated probes.
  --discovery-only     Skip live probe calls after local validation.
  --provider <name>    Check one provider instead of all.
  --model <id>         Override the checked model for --provider.
  --effort <value>     Override the checked effort for --provider.
  --timeout <dur>      Bound each check (for example 45s or 45).
  --project-root <dir> Inspect prompt assets under a project root.
  --json               Emit JSON (same as --format json).
  --format json|markdown Output format (default markdown).
  --help, -h           Show this help.
`
}

func providersUsage() string {
	return `Usage:
  minao providers [--json] [--format json|markdown]

List configured providers, harnesses, models, routing, and capabilities.
Configuration follows trusted defaults, personal config, and explicit
environment overrides; untrusted target config is never loaded.

Flags:
  --json               Emit JSON.
  --format json|markdown Output format (default markdown).
  --help, -h           Show this help.
`
}

func configUsage() string {
	return `Usage:
  minao config show [--json] [--format json|markdown]

Show the effective merged configuration with secrets and credential-shaped
values redacted. Untrusted project configuration is ignored unless explicitly
trusted.

Flags:
  --json               Emit JSON (default for config show).
  --format json|markdown Output format.
  --help, -h           Show this help.
`
}
