package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

// Version is set by GoReleaser via -ldflags -X for release builds.
var Version = "dev"

var errHelpRequested = errors.New("help requested")

// Options injects host dependencies into the CLI. Zero values select safe
// defaults from the process environment and standard streams.
type Options struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	// Environ overrides os.Environ() for all CLI environment lookups and
	// child process configuration. Nil uses os.Environ().
	Environ []string
	// WorkDir is the repository or working directory used for local review
	// sources. Empty uses os.Getwd().
	WorkDir string
	// Home and PathEnv override HOME and PATH discovery inputs.
	Home    string
	PathEnv string

	// Configuration trust and location overrides.
	ConfigDir          string
	ProjectRoot        string
	TrustedRoot        string
	TrustProjectConfig bool
	CI                 bool

	// Config replaces provider configuration loading when non-nil.
	Config *provider.Config
	// Registry replaces the loaded provider registry when non-nil.
	Registry *provider.Registry

	// Discovery injects provider credential/profile discovery. Nil uses
	// provider.NewOSDiscovery().
	Discovery provider.Discovery
	// Backends injects fake or custom backends keyed by provider name,
	// harness name, or backend ID.
	Backends map[string]review.Backend
	// BackendFor overrides backend construction entirely when non-nil. It
	// accepts either func(provider.ResolvedProvider) (review.Backend, error) or
	// func(provider.ResolvedProvider, string) (review.Backend, error), where the
	// second argument is the selected route model. NewApp validates and rejects
	// typed nil functions and unsupported values.
	BackendFor any
	// BackendCatalog injects an explicit adapter catalog. Nil uses the
	// compiled-in app.NewBackendCatalog().
	BackendCatalog *backend.Catalog
	// HTTPClient injects the HTTP transport for GitHub API and HTTP backend
	// tests. Nil uses safe defaults.
	HTTPClient *http.Client
	TempParent string
	Now        func() time.Time
	Version    string
}

// ReviewOptions is the parsed review invocation.
type ReviewOptions struct {
	Inputs           []string
	Changes          bool
	Staged           bool
	Base             string
	BaseSet          bool
	PR               int
	PRSet            bool
	Attachments      []string
	Instructions     string
	InstructionsSet  bool
	Focus            string
	FocusSet         bool
	Provider         string
	Profile          string
	Backend          string
	Model            string
	Effort           string
	ShellMode        string
	ShellModeSet     bool
	AllowShell       []string
	Format           output.Format
	Publish          bool
	Reviewers        []string
	Fix              bool
	DryRun           bool
	Repo             string
	Incremental      bool
	Watch            bool
	WatchInterval    time.Duration
	WatchIntervalSet bool
	WatchMaxRuns     int
	TransferLocal    bool
}

// Validate rejects invalid flag combinations and malformed values before any
// input, Git, model, or GitHub I/O.
func (o *ReviewOptions) Validate() error {
	modes := 0
	if len(o.Inputs) > 0 {
		modes++
	}
	if o.Changes {
		modes++
	}
	if o.Staged {
		modes++
	}
	if o.BaseSet {
		modes++
	}
	if o.PRSet {
		modes++
	}
	if modes == 0 && len(o.Attachments) == 0 {
		return errors.New("review requires a positional input, --changes, --staged, --base, --pr, or --attach")
	}
	if modes > 1 {
		return errors.New("review accepts only one input mode: positional inputs, --changes, --staged, --base, or --pr")
	}
	if len(o.Attachments) > 0 && o.PRSet {
		return errors.New("--attach cannot be combined with --pr; attach images to local material or Git changes")
	}
	if o.BaseSet && strings.TrimSpace(o.Base) == "" {
		return errors.New("--base requires a non-empty revision")
	}
	if o.PRSet && o.PR <= 0 {
		return errors.New("--pr requires a positive pull request number")
	}
	for i, input := range o.Inputs {
		if input == "" || strings.ContainsRune(input, '\x00') {
			return fmt.Errorf("input[%d] is empty or contains NUL", i)
		}
	}
	for i, attachment := range o.Attachments {
		if strings.TrimSpace(attachment) == "" || strings.ContainsRune(attachment, '\x00') {
			return fmt.Errorf("--attach[%d] is empty or contains NUL", i)
		}
	}
	if o.InstructionsSet && strings.TrimSpace(o.Instructions) == "" {
		return errors.New("--instructions requires non-empty text")
	}
	if o.FocusSet && strings.TrimSpace(o.Focus) == "" {
		return errors.New("--focus requires non-empty text")
	}
	if o.DryRun && o.Publish {
		return errors.New("--dry-run cannot be combined with --publish")
	}
	if o.DryRun && o.Fix {
		return errors.New("--dry-run cannot be combined with --fix")
	}
	if o.Publish && !o.PRSet {
		return errors.New("--publish requires --pr from a validated GitHub pull request")
	}
	if len(o.Reviewers) > 0 {
		if !o.Publish {
			return errors.New("--reviewer requires --publish")
		}
		if !o.PRSet {
			return errors.New("--reviewer requires --pr")
		}
		if _, err := publish.ParseReviewers(o.Reviewers); err != nil {
			return fmt.Errorf("invalid --reviewer: %w", err)
		}
	}
	if o.Fix && !o.PRSet {
		return errors.New("--fix requires --pr with a validated Git target and pull request metadata")
	}
	if o.Incremental && !(o.Changes || o.Staged || o.BaseSet || o.PRSet) {
		return errors.New("--incremental requires --changes, --staged, --base, or --pr")
	}
	if o.TransferLocal && !o.PRSet {
		return errors.New("--transfer-local requires --pr")
	}
	if o.TransferLocal && o.DryRun {
		return errors.New("--transfer-local cannot be combined with --dry-run")
	}
	if o.Watch {
		if !(o.Changes || o.Staged || o.BaseSet) {
			return errors.New("--watch is only available for local Git reviews (--changes, --staged, or --base)")
		}
		if o.DryRun || o.Publish || o.Fix || len(o.Reviewers) > 0 || o.TransferLocal {
			return errors.New("--watch cannot be combined with --dry-run, --publish, --fix, --reviewer, or --transfer-local")
		}
		if o.WatchMaxRuns < 0 {
			return errors.New("--watch-max-runs must be positive")
		}
	}
	if o.WatchInterval != 0 && o.WatchInterval < 10*time.Millisecond {
		return errors.New("--watch-interval must be at least 10ms")
	}
	if o.WatchIntervalSet && !o.Watch {
		return errors.New("--watch-interval requires --watch")
	}
	if o.WatchMaxRuns != 0 && !o.Watch {
		return errors.New("--watch-max-runs requires --watch")
	}
	if o.Repo != "" {
		if _, err := intake.RepositoryPath(o.Repo); err != nil {
			return fmt.Errorf("invalid --repo: %w", err)
		}
	}
	if o.Format == "" {
		o.Format = output.FormatMarkdown
	}
	if _, err := output.ParseFormat(string(o.Format)); err != nil {
		return err
	}
	if _, err := o.reviewPermissions(); err != nil {
		return fmt.Errorf("invalid review shell permissions: %w", err)
	}
	return nil
}

func (o ReviewOptions) reviewPermissions() (provider.ReviewPermissions, error) {
	if !o.ShellModeSet && strings.TrimSpace(o.ShellMode) == "" && len(o.AllowShell) == 0 {
		return provider.ReviewPermissions{}, nil
	}
	shell := o.ShellMode
	if strings.TrimSpace(shell) == "" && len(o.AllowShell) > 0 {
		shell = provider.ReviewShellAllowlist
	}
	return provider.NormalizeReviewPermissions(provider.ReviewPermissions{
		Shell:           shell,
		AllowedCommands: append([]string(nil), o.AllowShell...),
	})
}

// DoctorOptions is the parsed doctor invocation.
type DoctorOptions struct {
	Provider      string
	Model         string
	Effort        string
	DiscoveryOnly bool
	Format        output.Format
	Timeout       time.Duration
	ProjectRoot   string
}

// ProvidersOptions is the parsed providers invocation.
type ProvidersOptions struct {
	Format output.Format
}

// ConfigOptions is the parsed config show invocation.
type ConfigOptions struct {
	Format output.Format
}

func parseReviewArgs(args []string) (ReviewOptions, error) {
	opts := ReviewOptions{Format: output.FormatMarkdown}
	afterDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !afterDash && arg == "--" {
			afterDash = true
			continue
		}
		if afterDash || arg == "-" || !strings.HasPrefix(arg, "--") {
			if !afterDash && arg == "-h" {
				return ReviewOptions{}, errHelpRequested
			}
			if !afterDash && strings.HasPrefix(arg, "-") && arg != "-" {
				return ReviewOptions{}, fmt.Errorf("unknown flag %q", arg)
			}
			opts.Inputs = append(opts.Inputs, arg)
			continue
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return ReviewOptions{}, err
			}
			return ReviewOptions{}, errHelpRequested
		case "changes":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Changes = v
		case "staged":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Staged = v
		case "base":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			if strings.TrimSpace(value) == "" {
				return ReviewOptions{}, errors.New("--base requires a non-empty value")
			}
			opts.Base = strings.TrimSpace(value)
			opts.BaseSet = true
		case "pr":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			number, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || number <= 0 {
				return ReviewOptions{}, fmt.Errorf("--pr requires a positive integer, got %q", value)
			}
			opts.PR = number
			opts.PRSet = true
		case "attach":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Attachments = append(opts.Attachments, value)
		case "instructions":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Instructions = value
			opts.InstructionsSet = true
		case "focus":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Focus = value
			opts.FocusSet = true
		case "provider":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Provider = value
		case "profile":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Profile = value
		case "backend":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Backend = value
		case "model":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Model = value
		case "effort":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Effort = value
		case "shell-mode":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			switch value {
			case provider.ReviewShellReadOnly, provider.ReviewShellAllowlist, provider.ReviewShellFull:
			default:
				return ReviewOptions{}, fmt.Errorf("--shell-mode must be read-only, allowlist, or full")
			}
			opts.ShellMode = value
			opts.ShellModeSet = true
		case "allow-shell":
			value, err := flagValue(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.AllowShell = append(opts.AllowShell, value)
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return ReviewOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		case "publish":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Publish = v
		case "reviewer":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Reviewers = append(opts.Reviewers, value)
		case "fix":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Fix = v
		case "dry-run":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.DryRun = v
		case "repo":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Repo = value
		case "incremental":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Incremental = v
		case "transfer-local":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.TransferLocal = v
		case "watch":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			opts.Watch = v
		case "watch-interval":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			duration, err := time.ParseDuration(value)
			if err != nil || duration < 10*time.Millisecond {
				return ReviewOptions{}, fmt.Errorf("--watch-interval must be a duration of at least 10ms")
			}
			opts.WatchInterval = duration
			opts.WatchIntervalSet = true
		case "watch-max-runs":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ReviewOptions{}, err
			}
			count, err := strconv.Atoi(value)
			if err != nil || count <= 0 {
				return ReviewOptions{}, fmt.Errorf("--watch-max-runs must be a positive integer")
			}
			opts.WatchMaxRuns = count
		default:
			return ReviewOptions{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	if len(opts.AllowShell) > 0 && !opts.ShellModeSet {
		opts.ShellMode = provider.ReviewShellAllowlist
	}
	if opts.ShellModeSet || len(opts.AllowShell) > 0 {
		permissions, err := opts.reviewPermissions()
		if err != nil {
			return ReviewOptions{}, err
		}
		opts.ShellMode = permissions.Shell
		opts.AllowShell = permissions.AllowedCommands
	}
	return opts, nil
}

func parseDoctorArgs(args []string) (DoctorOptions, error) {
	opts := DoctorOptions{Format: output.FormatMarkdown}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return DoctorOptions{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			return DoctorOptions{}, errHelpRequested
		}
		if !strings.HasPrefix(arg, "--") {
			return DoctorOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return DoctorOptions{}, err
			}
			return DoctorOptions{}, errHelpRequested
		case "discovery-only":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.DiscoveryOnly = v
		case "json":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			if v {
				opts.Format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return DoctorOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		case "provider":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.Provider = value
		case "model":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.Model = value
		case "effort":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.Effort = value
		case "project-root":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.ProjectRoot = value
		case "timeout":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return DoctorOptions{}, err
			}
			duration, err := parseTimeoutFlag(value)
			if err != nil {
				return DoctorOptions{}, err
			}
			opts.Timeout = duration
		default:
			return DoctorOptions{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	return opts, nil
}

func parseProvidersArgs(args []string) (ProvidersOptions, error) {
	opts := ProvidersOptions{Format: output.FormatMarkdown}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return ProvidersOptions{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			return ProvidersOptions{}, errHelpRequested
		}
		if !strings.HasPrefix(arg, "--") {
			return ProvidersOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return ProvidersOptions{}, err
			}
			return ProvidersOptions{}, errHelpRequested
		case "json":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ProvidersOptions{}, err
			}
			if v {
				opts.Format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ProvidersOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return ProvidersOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		default:
			return ProvidersOptions{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	return opts, nil
}

func parseConfigArgs(args []string) (ConfigOptions, error) {
	opts := ConfigOptions{Format: output.FormatJSON}
	if len(args) == 0 {
		return ConfigOptions{}, errors.New("config requires the show subcommand")
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		return ConfigOptions{}, errHelpRequested
	}
	if args[0] != "show" {
		return ConfigOptions{}, fmt.Errorf("unknown config subcommand %q", args[0])
	}
	args = args[1:]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			if i+1 < len(args) {
				return ConfigOptions{}, fmt.Errorf("unexpected argument %q", args[i+1])
			}
			break
		}
		if arg == "-h" || arg == "--help" {
			return ConfigOptions{}, errHelpRequested
		}
		if !strings.HasPrefix(arg, "--") {
			return ConfigOptions{}, fmt.Errorf("unexpected argument %q", arg)
		}
		name, inline, hasEq := splitFlag(arg)
		switch name {
		case "help":
			if _, err := boolValue(name, inline, hasEq); err != nil {
				return ConfigOptions{}, err
			}
			return ConfigOptions{}, errHelpRequested
		case "json":
			v, err := boolValue(name, inline, hasEq)
			if err != nil {
				return ConfigOptions{}, err
			}
			if v {
				opts.Format = output.FormatJSON
			}
		case "format":
			value, err := nonEmptyFlag(args, &i, name, inline, hasEq)
			if err != nil {
				return ConfigOptions{}, err
			}
			format, err := output.ParseFormat(value)
			if err != nil {
				return ConfigOptions{}, fmt.Errorf("--format must be json or markdown: %v", err)
			}
			opts.Format = format
		default:
			return ConfigOptions{}, fmt.Errorf("unknown flag --%s", name)
		}
	}
	return opts, nil
}

func splitFlag(arg string) (name, value string, hasEq bool) {
	body := strings.TrimPrefix(arg, "--")
	if idx := strings.IndexByte(body, '='); idx >= 0 {
		return body[:idx], body[idx+1:], true
	}
	return body, "", false
}

func flagValue(args []string, i *int, name, inline string, hasEq bool) (string, error) {
	if hasEq {
		return inline, nil
	}
	if *i+1 >= len(args) {
		return "", fmt.Errorf("flag --%s requires a value", name)
	}
	*i++
	return args[*i], nil
}

func nonEmptyFlag(args []string, i *int, name, inline string, hasEq bool) (string, error) {
	value, err := flagValue(args, i, name, inline, hasEq)
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsRune(value, '\x00') {
		return "", fmt.Errorf("flag --%s requires a non-empty value", name)
	}
	return value, nil
}

func boolValue(name, inline string, hasEq bool) (bool, error) {
	if !hasEq {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(inline)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("flag --%s requires a boolean value", name)
	}
}

func parseTimeoutFlag(value string) (time.Duration, error) {
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 1 {
			return 0, errors.New("--timeout must be at least one second")
		}
		return time.Duration(seconds) * time.Second, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < time.Second {
		return 0, errors.New("--timeout must be a duration of at least one second")
	}
	return duration, nil
}
