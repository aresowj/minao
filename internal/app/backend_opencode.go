package app

import (
	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/opencode"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func opencodeDefinition() backend.Definition {
	return backend.Definition{
		ID:          "opencode",
		InvokeModes: []string{"opencode-run"},
		Factory:     buildOpencodeBackend,
	}
}

func opencodeConfig(rp provider.ResolvedProvider, opts backend.BuildOptions) (opencode.Config, error) {
	permissions := opts.Config.Settings.Permissions
	cfg := opencode.Config{
		ID:                   rp.HarnessName,
		AllowProfileAuth:     opts.AllowProfileAuth,
		ProfileAuthKey:       rp.Provider.ProfileAuthKey,
		ProfileAuthPath:      rp.Provider.ProfileAuthPath,
		Binary:               binaryFor(opts, rp),
		Home:                 opts.Home,
		PathEnv:              opts.PathEnv,
		Source:               opts.SourceEnv,
		Credentials:          declaredCredentials(opts.LookupEnv, rp.Provider),
		TempParent:           opts.TempParent,
		Fresh:                opts.FreshOpenCode,
		InstallNpmPackage:    rp.Harness.InstallNpmPackage,
		InstallNpmVersion:    rp.Harness.InstallNpmVersion,
		MaxSteps:             rp.Harness.MaxSteps,
		AutoFix:              opts.FixEnabled,
		ShellMode:            permissions.Shell,
		AllowedShellCommands: append([]string(nil), permissions.AllowedCommands...),
		TimeoutSeconds:       rp.Harness.TimeoutSeconds,
		MaxInputBytes:        int64(rp.Harness.Capabilities.MaxInputBytes),
	}
	if len(opts.Config.Settings.ModelOptions) > 0 {
		cfg.ModelOptions = opts.Config.Settings.ModelOptions
	}
	if opts.InstallSkills {
		manifest, err := provider.DefaultSkills()
		if err != nil {
			return opencode.Config{}, review.WrapError(review.ClassInvalidRequest, "app.backend", err)
		}
		cfg.Skills = opencode.SkillManifest{Schema: manifest.Schema, Version: manifest.Version}
		for _, skill := range manifest.Skills {
			cfg.Skills.Skills = append(cfg.Skills.Skills, opencode.Skill{
				Name: skill.Name, Repo: skill.Repo, Commit: skill.Commit,
				Path: skill.Path, Entrypoint: skill.Entrypoint, Description: skill.Description,
			})
		}
		cfg.InstallSkills = true
	}
	return cfg, nil
}

func buildOpencodeBackend(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
	cfg, err := opencodeConfig(rp, opts)
	if err != nil {
		return nil, err
	}
	built, err := opencode.New(cfg)
	if err != nil {
		return nil, err
	}
	return built, nil
}
