package app

import (
	"strings"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/provider"
)

// NewBackendCatalog returns the explicit catalog of built-in backend adapters.
//
// This is additive staged work: internal/cli still constructs backends through
// its legacy switch in registry.go, and the follow-up migration (PR-3) switches
// production callers to this catalog and removes that duplicate switch.
func NewBackendCatalog() (*backend.Catalog, error) {
	return backend.NewCatalog(
		claudeDefinition(),
		opencodeDefinition(),
		codexDefinition(),
		httpDefinition(),
	)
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

func declaredCredentials(lookup func(string) (string, bool), p provider.Provider) map[string]string {
	creds := make(map[string]string)
	if lookup == nil {
		return creds
	}
	for _, name := range providerDeclaredEnvNames(p) {
		if value, ok := lookup(name); ok && strings.TrimSpace(value) != "" {
			creds[name] = value
		}
	}
	return creds
}

func binaryFor(opts backend.BuildOptions, rp provider.ResolvedProvider) string {
	if value := opts.Binaries[rp.HarnessName]; value != "" {
		return value
	}
	return rp.Harness.Binary
}

func modelForProvider(reg *provider.Registry, rp provider.ResolvedProvider, providerOverride, modelOverride string) string {
	if modelOverride == "" {
		return rp.Provider.Model
	}
	if providerOverride != "" {
		if reg != nil {
			if canonical, err := reg.ResolveProviderName(providerOverride); err == nil && canonical == rp.Name {
				return modelOverride
			}
		}
		return rp.Provider.Model
	}
	if reg != nil && reg.InferProviderForModel(modelOverride) == rp.Name {
		return modelOverride
	}
	return rp.Provider.Model
}
