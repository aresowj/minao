package app

import (
	"path/filepath"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/codex"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func codexDefinition() backend.Definition {
	return backend.Definition{
		ID:          "codex",
		InvokeModes: []string{"codex-exec"},
		Factory:     buildCodexBackend,
	}
}

func codexOptions(rp provider.ResolvedProvider, opts backend.BuildOptions) codex.Options {
	authNames := append([]string(nil), providerDeclaredEnvNames(rp.Provider)...)
	if len(authNames) == 0 {
		authNames = append(authNames, codex.DefaultAuthEnvNames...)
	}
	return codex.Options{
		ID:         rp.HarnessName,
		Binary:     binaryFor(opts, rp),
		Home:       opts.Home,
		PathEnv:    opts.PathEnv,
		Source:     opts.SourceEnv,
		TempParent: opts.TempParent,
		Auth: codex.AuthOptions{
			EnvNames:        authNames,
			UseProfile:      opts.AllowProfileAuth,
			SourceCodexHome: filepath.Join(opts.Home, ".codex"),
		},
		MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
		MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
	}
}

func buildCodexBackend(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
	built, err := codex.New(codexOptions(rp, opts))
	if err != nil {
		return nil, err
	}
	return built, nil
}
