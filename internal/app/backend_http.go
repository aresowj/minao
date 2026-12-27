package app

import (
	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/openai"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func httpDefinition() backend.Definition {
	return backend.Definition{
		ID:          "http",
		InvokeModes: []string{"openai-http"},
		Factory:     buildHTTPBackend,
	}
}

func httpConfig(rp provider.ResolvedProvider, opts backend.BuildOptions) openai.Config {
	model := modelForProvider(opts.Registry, rp, opts.ProviderOverride, opts.ModelOverride)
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
	return openai.Config{
		ID:                rp.HarnessName,
		BaseURL:           rp.Provider.BaseURL,
		Model:             model,
		APIKeyEnv:         apiKeyEnv,
		MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
		MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
		HTTPClient:        opts.HTTPClient,
	}
}

func buildHTTPBackend(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
	built, err := openai.New(httpConfig(rp, opts))
	if err != nil {
		return nil, err
	}
	return built, nil
}
