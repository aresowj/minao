package ci

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aresowj/freshayes/internal/integration/github/intake"
	"github.com/aresowj/freshayes/internal/provider"
	"github.com/aresowj/freshayes/internal/review"
	rt "github.com/aresowj/freshayes/internal/runtime"
)

func (r *Runner) loadConfig(ctx context.Context, policyRoot, workspaceDir string, explicit provider.Settings) (provider.Config, error) {
	if err := ctx.Err(); err != nil {
		return provider.Config{}, err
	}
	if r.opts.Config != nil {
		cfg := *r.opts.Config
		if r.opts.Registry != nil {
			cfg.Registry = r.opts.Registry.Clone()
		} else if cfg.Registry != nil {
			cfg.Registry = cfg.Registry.Clone()
		}
		if cfg.Registry == nil {
			reg, err := provider.DefaultRegistry()
			if err != nil {
				return provider.Config{}, err
			}
			cfg.Registry = reg
		}
		if cfg.Registry == nil {
			return provider.Config{}, errors.New("config registry is nil")
		}
		return cfg, nil
	}
	cfg, err := provider.Load(provider.LoadOptions{
		ProjectRoot:        workspaceDir,
		TrustedRoot:        policyRoot,
		TrustProjectConfig: false,
		CI:                 true,
		ConfigDir:          filepath.Join(policyRoot, ".freshayes"),
		Explicit:           explicit,
	})
	if err != nil {
		return provider.Config{}, err
	}
	if r.opts.Registry != nil {
		cfg.Registry = r.opts.Registry.Clone()
	}
	return cfg, nil
}

func (r *Runner) githubClient() (*intake.Client, error) {
	baseURL := strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_GITHUB_API_URL"), r.env("GITHUB_API_URL")))
	token := strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_GITHUB_TOKEN"), r.env("GH_TOKEN"), r.env("GITHUB_TOKEN")))
	return intake.NewClient(intake.ClientOptions{
		BaseURL:    baseURL,
		Token:      token,
		HTTPClient: r.opts.HTTPClient,
	})
}

func (r *Runner) discovery() provider.Discovery {
	if r.opts.Discovery != nil {
		return r.opts.Discovery
	}
	return provider.NewOSDiscovery()
}

func (r *Runner) backendEnvSecrets() []string {
	// Secret values are read only to redact diagnostics and to verify state.
	names := []string{"GITHUB_TOKEN", "GH_TOKEN", "FRESHAYES_GITHUB_TOKEN"}
	reg := r.opts.Registry
	if reg == nil && r.opts.Config != nil {
		reg = r.opts.Config.Registry
	}
	if reg == nil {
		if defaultReg, err := provider.DefaultRegistry(); err == nil {
			reg = defaultReg
		}
	}
	if reg != nil {
		for _, p := range reg.Providers {
			names = append(names, p.AuthEnvVars...)
			names = append(names, p.CandidateEnvVars...)
			if p.ProbeEnvVar != "" {
				names = append(names, p.ProbeEnvVar)
			}
		}
	}
	names = append(names, "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_API_KEY", "COMMANDCODE_API_KEY", "DEEPSEEK_API_KEY", "OPENCODE_API_KEY", "OPENROUTER_API_KEY")
	return names
}

func (r *Runner) secretValues() []string {
	seen := make(map[string]bool)
	var values []string
	for _, name := range r.backendEnvSecrets() {
		if seen[name] {
			continue
		}
		seen[name] = true
		if value := r.env(name); len(value) >= 4 {
			values = append(values, value)
		}
	}
	return values
}

func (r *Runner) newObserver() review.Observer {
	redactor := rt.NewRedactor(r.secretValues()...)
	return review.ObserverFunc(func(progress review.Progress) {
		line := strings.TrimSpace(progress.Stage)
		if msg := strings.TrimSpace(progress.Message); msg != "" {
			if line == "" {
				line = msg
			} else {
				line += ": " + msg
			}
		}
		if line == "" {
			return
		}
		line = redactor.Redact(line)
		line = strings.ReplaceAll(line, "\n", " ")
		line = strings.ReplaceAll(line, "\r", " ")
		if len(line) > 512 {
			line = line[:509] + "..."
		}
		fmt.Fprintf(r.opts.Stderr, "freshayes ci: %s\n", line)
	})
}

func (r *Runner) workflowRunURL(repo, runID string) string {
	runID = strings.TrimSpace(runID)
	if runID == "" || !runIDTokenRE.MatchString(runID) {
		return ""
	}
	if _, err := intake.RepositoryPath(repo); err != nil {
		return ""
	}
	server := strings.TrimSpace(r.env("GITHUB_SERVER_URL"))
	if server == "" || !strings.HasPrefix(server, "https://") || strings.ContainsAny(server, "\r\n") {
		return ""
	}
	return strings.TrimRight(server, "/") + "/" + repo + "/actions/runs/" + runID
}

func (r *Runner) env(name string) string {
	value := ""
	for _, entry := range r.opts.Environ {
		key, val, ok := strings.Cut(entry, "=")
		if ok && key == name {
			value = val
		}
	}
	return value
}

func (r *Runner) envBool(names ...string) bool {
	for _, name := range names {
		raw, ok := r.lookupEnv(name)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "yes", "on":
			return true
		default:
			return false
		}
	}
	return false
}

func (r *Runner) lookupEnv(name string) (string, bool) {
	for i := len(r.opts.Environ) - 1; i >= 0; i-- {
		key, value, ok := strings.Cut(r.opts.Environ[i], "=")
		if ok && key == name {
			return value, true
		}
	}
	return "", false
}

func (r *Runner) intEnv(name string, fallback int) int {
	raw := strings.TrimSpace(r.env(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func (r *Runner) envSettings(base provider.Settings) (provider.Settings, error) {
	if len(base.ModelOptions) == 0 {
		raw := firstNonEmpty(r.env("FRESHAYES_MODEL_OPTIONS"), r.env("PR_REVIEW_MODEL_OPTIONS"))
		if strings.TrimSpace(raw) != "" {
			options, err := provider.ParseModelOptions(raw)
			if err != nil {
				return provider.Settings{}, err
			}
			base.ModelOptions = options
		}
	}
	if strings.TrimSpace(base.Provider) == "" && strings.TrimSpace(base.Model) == "" {
		base.Provider = strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_PROVIDER"), r.env("PR_REVIEW_PROVIDER")))
		base.Model = strings.TrimSpace(firstNonEmpty(r.env("FRESHAYES_MODEL"), r.env("PR_REVIEW_MODEL")))
	}
	if strings.TrimSpace(base.Effort) == "" {
		base.Effort = strings.TrimSpace(r.env("FRESHAYES_EFFORT"))
	}
	return base, nil
}
