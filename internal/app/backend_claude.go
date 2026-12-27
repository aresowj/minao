package app

import (
	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/claude"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func claudeDefinition() backend.Definition {
	return backend.Definition{
		ID:          "claude",
		InvokeModes: []string{"claude-builtin-review"},
		Factory:     buildClaudeBackend,
	}
}

func claudeOptions(rp provider.ResolvedProvider, opts backend.BuildOptions) claude.Options {
	claudeOpts := claude.Options{
		Binary:            binaryFor(opts, rp),
		Home:              opts.Home,
		TempParent:        opts.TempParent,
		SourceEnv:         opts.SourceEnv,
		PathEnv:           opts.PathEnv,
		Credentials:       declaredCredentials(opts.LookupEnv, rp.Provider),
		AllowProfileAuth:  opts.AllowProfileAuth,
		MaxInputBytes:     int64(rp.Harness.Capabilities.MaxInputBytes),
		MaxTimeoutSeconds: rp.Harness.Capabilities.MaxTimeoutSeconds,
	}
	if opts.FixEnabled {
		claudeOpts.FixPolicy = claude.FixPolicy{
			Allowed:  true,
			Verified: true,
			HeadRef:  opts.FixGrant.HeadRef,
			BaseRef:  opts.FixGrant.BaseRef,
			HeadOID:  opts.FixGrant.HeadOID,
		}
	}
	return claudeOpts
}

func buildClaudeBackend(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
	built, err := claude.New(claudeOptions(rp, opts))
	if err != nil {
		return nil, err
	}
	return built, nil
}
