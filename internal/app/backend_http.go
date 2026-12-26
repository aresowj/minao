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

func buildHTTPBackend(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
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
	built, err := openai.New(openai.Config{
		ID:                rp.HarnessName,
		BaseURL:           rp.Provider.BaseURL,
		Model:             model,
		APIKeyEnv:         apiKeyEnv,
		MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
		MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
		HTTPClient:        opts.HTTPClient,
	})
	if err != nil {
		return nil, err
	}
	return built, nil
}
