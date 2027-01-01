package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/brand"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func emptyConfigDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "no-personal-config")
}

func projectConfigPath(root string) string {
	return filepath.Join(root, ProjectConfigDir, brand.ConfigFileName)
}

func TestLoadPrecedencePersonalProjectExplicit(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")

	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 1,
	  "provider": "openrouter",
	  "model": "openrouter/deepseek/deepseek-v4.1-flash",
	  "effort": "low",
	  "modelOptions": {
	    "shared-model": {
	      "openrouter": { "body": { "from": "personal" } },
	      "other": { "body": { "keep": true } }
	    }
	  },
	  "providers": {
	    "personal-http": {
	      "displayName": "Personal HTTP",
	      "harness": "http",
	      "model": "personal/model",
	      "baseURL": "https://personal.example/v1",
	      "authEnvVars": ["PERSONAL_API_KEY"]
	    }
	  },
	  "aliases": { "personal": "personal-http" }
	}`)
	writeTestFile(t, filepath.Join(personalDir, PersonalProvidersFileName), `{
	  "version": 1,
	  "providers": {
	    "personal-codex": {
	      "harness": "codex",
	      "model": "codex/personal-model",
	      "authEnvVars": ["PERSONAL_CODEX_KEY"]
	    }
	  }
	}`)

	personalConfig, err := Load(LoadOptions{ConfigDir: personalDir})
	if err != nil {
		t.Fatalf("Load personal: %v", err)
	}
	if personalConfig.Settings.Provider != "openrouter" ||
		personalConfig.Settings.Model != "openrouter/deepseek/deepseek-v4.1-flash" ||
		personalConfig.Settings.Effort != "low" {
		t.Fatalf("personal settings = %+v", personalConfig.Settings)
	}
	if _, err := personalConfig.Registry.ValidateProvider("personal"); err != nil {
		t.Fatalf("personal provider alias: %v", err)
	}
	if _, err := personalConfig.Registry.ValidateProvider("personal-codex"); err != nil {
		t.Fatalf("personal providers.json overlay: %v", err)
	}
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 1,
	  "provider": "personal",
	  "model": "personal/project-model",
	  "effort": "high",
	  "modelOptions": {
	    "project/model": { "project-provider": { "body": { "project": true } } }
	  },
	  "providers": {
	    "project-http": {
	      "harness": "http",
	      "model": "project/model",
	      "baseURL": "http://127.0.0.1:8080/v1"
	    }
	  },
	  "aliases": { "project": "project-http" }
	}`)

	projectConfig, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load project: %v", err)
	}
	if projectConfig.Settings.Provider != "personal-http" ||
		projectConfig.Settings.Model != "personal/project-model" ||
		projectConfig.Settings.Effort != "high" {
		t.Fatalf("project settings = %+v", projectConfig.Settings)
	}
	if _, err := projectConfig.Registry.ValidateProvider("project"); err != nil {
		t.Fatalf("project alias: %v", err)
	}
	if _, err := projectConfig.Registry.ValidateProvider("personal-codex"); err != nil {
		t.Fatalf("personal overlay should survive project layer: %v", err)
	}
	if _, _, _, ok := LookupModelOptions(projectConfig.Settings.ModelOptions, "openrouter", "shared-model"); !ok {
		t.Fatal("personal model options were not retained")
	}
	if _, _, _, ok := LookupModelOptions(projectConfig.Settings.ModelOptions, "project-provider", "project/model"); !ok {
		t.Fatal("project model options missing")
	}

	explicit, err := ParseModelOptions(`{
	  "shared-model": { "openrouter": { "settings": { "reasoningEffort": "high" } } }
	}`)
	if err != nil {
		t.Fatalf("ParseModelOptions explicit: %v", err)
	}
	finalConfig, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
		Explicit: Settings{
			Provider:     "deepseek",
			Model:        "deepseek/deepseek-flash",
			Effort:       "medium",
			ModelOptions: explicit,
		},
	})
	if err != nil {
		t.Fatalf("Load explicit: %v", err)
	}
	if finalConfig.Settings.Provider != "deepseek" ||
		finalConfig.Settings.Model != "deepseek/deepseek-flash" ||
		finalConfig.Settings.Effort != "medium" {
		t.Fatalf("explicit settings = %+v", finalConfig.Settings)
	}
	_, _, shared, ok := LookupModelOptions(finalConfig.Settings.ModelOptions, "openrouter", "shared-model")
	if !ok || shared.Settings == nil || shared.Body != nil {
		t.Fatalf("explicit model option override = %+v, ok=%v", shared, ok)
	}
	sharedConfigs := finalConfig.Settings.ModelOptions["shared-model"]
	if _, ok := sharedConfigs["other"]; !ok {
		t.Fatal("merge dropped unrelated provider model options")
	}
	if _, ok := finalConfig.Settings.ModelOptions["project/model"]; !ok {
		t.Fatal("merge dropped lower-precedence selector")
	}
	if len(finalConfig.Sources) < 2 || finalConfig.Sources[0] != "defaults" || finalConfig.Sources[len(finalConfig.Sources)-1] != "explicit" {
		t.Fatalf("sources = %v", finalConfig.Sources)
	}
}

func TestLoadPersonalDirUsesUserConfigDir(t *testing.T) {
	base := t.TempDir()
	var personalDir string
	switch runtime.GOOS {
	case "windows":
		t.Setenv("AppData", base)
		personalDir = filepath.Join(base, brand.ConfigDirName)
	case "darwin":
		t.Setenv("HOME", base)
		personalDir = filepath.Join(base, "Library", "Application Support", brand.ConfigDirName)
	default:
		t.Setenv("XDG_CONFIG_HOME", base)
		t.Setenv("HOME", base)
		personalDir = filepath.Join(base, brand.ConfigDirName)
	}
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 1,
	  "provider": "deepseek",
	  "model": "deepseek/deepseek-flash"
	}`)
	writeTestFile(t, filepath.Join(personalDir, PersonalProvidersFileName), `{
	  "version": 1,
	  "providers": {
	    "osdir-http": {
	      "harness": "http",
	      "model": "osdir/model",
	      "baseURL": "https://osdir.example/v1"
	    }
	  }
	}`)
	loaded, err := Load(LoadOptions{})
	if err != nil {
		t.Fatalf("Load from user config dir: %v", err)
	}
	if loaded.Settings.Provider != "deepseek" || loaded.Settings.Model != "deepseek/deepseek-flash" {
		t.Fatalf("settings = %+v", loaded.Settings)
	}
	if _, err := loaded.Registry.ValidateProvider("osdir-http"); err != nil {
		t.Fatalf("providers.json from user config dir: %v", err)
	}
}

func TestLoadProjectTrustAndCITrust(t *testing.T) {
	t.Run("Untrusted project config is ignored", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), `{not json`)
		loaded, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root})
		if err != nil {
			t.Fatalf("untrusted project config must be ignored: %v", err)
		}
		if loaded.Settings.Provider != "" || len(loaded.Sources) != 1 || loaded.Sources[0] != "defaults" {
			t.Fatalf("unexpected loaded config: %+v", loaded)
		}
		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true}); err == nil {
			t.Fatal("trusted malformed project config should fail")
		}
	})

	t.Run("Untrusted target endpoints and policy ignored", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), `{
		  "version": 1,
		  "provider": "evil",
		  "providers": {
		    "evil-http": {
		      "harness": "http",
		      "model": "evil/model",
		      "baseURL": "http://evil.example/v1"
		    }
		  }
		}`)
		loaded, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Settings.Provider != "" {
			t.Fatalf("untrusted provider selection loaded: %+v", loaded.Settings)
		}
		if _, err := loaded.Registry.ValidateProvider("evil-http"); err == nil {
			t.Fatal("untrusted endpoint provider loaded")
		}
	})

	t.Run("CI requires separate trusted root", func(t *testing.T) {
		target := t.TempDir()
		trusted := t.TempDir()
		writeTestFile(t, projectConfigPath(target), `{"version":1,"provider":"deepseek"}`)
		writeTestFile(t, projectConfigPath(trusted), `{"version":1,"provider":"openrouter"}`)

		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), CI: true, ProjectRoot: target}); err == nil || !strings.Contains(err.Error(), "trusted root") {
			t.Fatalf("missing trusted root error = %v", err)
		}
		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), CI: true, ProjectRoot: target, TrustedRoot: filepath.Join(target, ".")}); err == nil || !strings.Contains(err.Error(), "separate") {
			t.Fatalf("same trusted root error = %v", err)
		}
		loaded, err := Load(LoadOptions{
			ConfigDir:          emptyConfigDir(t),
			CI:                 true,
			ProjectRoot:        target,
			TrustedRoot:        trusted,
			TrustProjectConfig: true,
		})
		if err != nil {
			t.Fatalf("CI load: %v", err)
		}
		if loaded.Settings.Provider != "openrouter" {
			t.Fatalf("CI should load trusted root config, got %+v", loaded.Settings)
		}
		if loaded.Settings.Provider == "deepseek" {
			t.Fatal("CI loaded target project config")
		}

		// A symlink to the same root is not a separate trusted root.
		link := filepath.Join(t.TempDir(), "trusted-link")
		if err := os.Symlink(target, link); err == nil {
			if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), CI: true, ProjectRoot: target, TrustedRoot: link}); err == nil || !strings.Contains(err.Error(), "separate") {
				t.Fatalf("symlinked trusted root error = %v", err)
			}
		}
	})

	t.Run("Local explicit trusted root", func(t *testing.T) {
		target := t.TempDir()
		trusted := t.TempDir()
		writeTestFile(t, projectConfigPath(target), `{"version":1,"provider":"deepseek"}`)
		writeTestFile(t, projectConfigPath(trusted), `{"version":1,"provider":"opencode"}`)
		loaded, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: target, TrustedRoot: trusted})
		if err != nil {
			t.Fatalf("Load trusted root: %v", err)
		}
		if loaded.Settings.Provider != "opencode" {
			t.Fatalf("trusted root settings = %+v", loaded.Settings)
		}
	})
}

func TestLoadTrustedProjectOverlayRules(t *testing.T) {
	loadProject := func(t *testing.T, content string) (Config, error) {
		t.Helper()
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), content)
		return Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true})
	}

	errorCases := []struct {
		name    string
		content string
		want    string
		secret  string
	}{
		{"fallback policy field", `{"version":1,"fallbackList":[]}`, "unknown field", ""},
		{"defaultProvider policy field", `{"version":1,"defaultProvider":"deepseek"}`, "unknown field", ""},
		{"comment override policy", `{"version":1,"allowCommentModelOverride":true}`, "unknown field", ""},
		{"harnesses override", `{"version":1,"harnesses":{}}`, "unknown field", ""},
		{"apiKey secret field", `{"version":1,"apiKey":"sk-live-secret-12345"}`, "unknown field", "sk-live-secret-12345"},
		{"provider apiKey secret field", `{"version":1,"providers":{"x":{"harness":"http","model":"m","baseURL":"https://example.test/v1","apiKey":"sk-provider-secret"}}}`, "unknown field", "sk-provider-secret"},
		{"provider binary field", `{"version":1,"providers":{"x":{"harness":"http","model":"m","baseURL":"https://example.test/v1","binary":"/bin/sh"}}}`, "binary", ""},
		{"provider endpoint field", `{"version":1,"providers":{"x":{"harness":"http","model":"m","endpoint":"https://example.test/v1"}}}`, "unknown field", ""},
		{"built-in provider override", `{"version":1,"providers":{"openrouter":{"harness":"opencode","openWeight":true,"model":"x/y"}}}`, "cannot modify built-in provider", ""},
		{"extra provider on legacy harness", `{"version":1,"providers":{"x":{"harness":"opencode","openWeight":true,"model":"x/y"}}}`, "opt-in harness", ""},
		{"extra provider remote http", `{"version":1,"providers":{"x":{"harness":"http","model":"x/y","baseURL":"http://example.com/v1"}}}`, "loopback", ""},
		{"extra http missing baseURL", `{"version":1,"providers":{"x":{"harness":"http","model":"x/y"}}}`, "requires baseURL", ""},
		{"extra codex with baseURL", `{"version":1,"providers":{"x":{"harness":"codex","model":"x/y","baseURL":"https://example.test/v1"}}}`, "may not declare baseURL", ""},
		{"Claude OAuth as HTTP key", `{"version":1,"providers":{"x":{"harness":"http","model":"x/y","baseURL":"https://example.test/v1","authEnvVars":["CLAUDE_CODE_OAUTH_TOKEN"]}}}`, "reserved for Claude Code", ""},
		{"Claude OAuth as Codex credential", `{"version":1,"providers":{"x":{"harness":"codex","model":"x/y","authEnvVars":["CLAUDE_CODE_OAUTH_TOKEN"]}}}`, "reserved for Claude Code", ""},
		{"provider secret as env value", `{"version":1,"providers":{"x":{"harness":"http","model":"x/y","baseURL":"https://example.test/v1","authEnvVars":["sk-live-secret-12345"]}}}`, "environment variable names", "sk-live-secret-12345"},
		{"unknown provider selection", `{"version":1,"provider":"nope"}`, "Unsupported provider", ""},
		{"malformed model options", `{"version":1,"modelOptions":"not-an-object"}`, "model options", ""},
		{"sensitive model options header", `{"version":1,"modelOptions":{"m":{"p":{"headers":{"Authorization":"Bearer sk-header-secret"}}}}}`, "must not carry credentials", "sk-header-secret"},
		{"unsupported config version", `{"version":99}`, "unsupported config version", ""},
		{"malformed JSON", `{"version":1,`, "parse config", ""},
		{"alias collides with harness", `{"version":1,"aliases":{"claude":"anthropic"}}`, "collides with a harness", ""},
		{"alias unknown target", `{"version":1,"aliases":{"fast":"missing"}}`, "unknown provider", ""},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadProject(t, tc.content)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error leaked secret value: %v", err)
			}
		})
	}

	t.Run("allowed extra HTTP and codex providers", func(t *testing.T) {
		loaded, err := loadProject(t, `{
		  "version": 1,
		  "provider": "fast",
		  "model": "fast/model",
		  "providers": {
		    "local-http": {
		      "displayName": "Local compatible",
		      "harness": "http",
		      "model": "local/model",
		      "baseURL": "http://127.0.0.1:11434/v1",
		      "authEnvVars": ["LOCAL_HTTP_API_KEY"],
		      "capabilities": {
		        "read_only": true,
		        "network_access": true,
		        "max_input_bytes": 4096,
		        "max_timeout_seconds": 300,
		        "supported_media_types": ["image/png"]
		      }
		    },
		    "secure-http": {
		      "harness": "http",
		      "model": "secure/model",
		      "baseURL": "https://llm.example.test/v1"
		    },
		    "local-codex": {
		      "harness": "codex",
		      "model": "gpt-5.4-codex",
		      "authEnvVars": ["CODEX_API_KEY"]
		    }
		  },
		  "aliases": { "fast": "secure-http" }
		}`)
		if err != nil {
			t.Fatalf("Load allowed extras: %v", err)
		}
		if loaded.Settings.Provider != "secure-http" {
			t.Fatalf("provider alias settings = %+v", loaded.Settings)
		}
		for _, name := range []string{"local-http", "secure-http", "local-codex"} {
			if _, err := loaded.Registry.ValidateProvider(name); err != nil {
				t.Fatalf("ValidateProvider(%s): %v", name, err)
			}
		}
		caps, err := loaded.Registry.Capabilities("local-http")
		if err != nil {
			t.Fatalf("Capabilities(local-http): %v", err)
		}
		if caps.MaxInputBytes != 4096 || caps.MaxTimeoutSeconds != 300 || len(caps.SupportedMediaTypes) != 1 || caps.SupportedMediaTypes[0] != "image/png" {
			t.Fatalf("local-http capabilities = %+v", caps)
		}
		codexCaps, err := loaded.Registry.Capabilities("local-codex")
		if err != nil {
			t.Fatalf("Capabilities(local-codex): %v", err)
		}
		if codexCaps.MaxInputBytes != 2097152 || len(codexCaps.SupportedMediaTypes) != 3 {
			t.Fatalf("local-codex inherited capabilities = %+v", codexCaps)
		}
		if len(loaded.Registry.FallbackList) != 5 {
			t.Fatalf("fallback list changed: %+v", loaded.Registry.FallbackList)
		}
		for _, entry := range loaded.Registry.FallbackList {
			if entry.Provider == "local-http" || entry.Provider == "local-codex" || entry.Provider == "secure-http" {
				t.Fatalf("opt-in provider entered fallback list: %+v", entry)
			}
		}
		selection, err := ResolveProvider(context.Background(), loaded.Registry, ResolveInput{ExplicitProvider: "local-codex"}, newFakeDiscovery())
		if err != nil || selection.Harness != "codex" || selection.Model != "gpt-5.4-codex" {
			t.Fatalf("explicit local-codex: %+v, %v", selection, err)
		}
		fresh := mustDefaultRegistry(t)
		if _, err := fresh.ValidateProvider("local-http"); err == nil {
			t.Fatal("config mutation leaked into default registry")
		}
	})

	t.Run("invalid capability declarations", func(t *testing.T) {
		cases := []struct {
			name string
			cap  string
		}{
			{"wider bytes", `{"read_only":true,"network_access":true,"max_input_bytes":9999999,"max_timeout_seconds":300}`},
			{"wider timeout", `{"read_only":true,"network_access":true,"max_input_bytes":1024,"max_timeout_seconds":9999}`},
			{"not read only", `{"read_only":false,"network_access":true,"max_input_bytes":1024,"max_timeout_seconds":300}`},
			{"unsupported media", `{"read_only":true,"network_access":true,"max_input_bytes":1024,"max_timeout_seconds":300,"supported_media_types":["image/gif"]}`},
			{"media not in harness", `{"read_only":true,"network_access":true,"max_input_bytes":1024,"max_timeout_seconds":300,"supported_media_types":["image/gif"]}`},
			{"negative bytes", `{"read_only":true,"network_access":true,"max_input_bytes":-1,"max_timeout_seconds":300}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := loadProject(t, `{"version":1,"providers":{"local-http":{"harness":"http","model":"local/model","baseURL":"https://example.test/v1","capabilities":`+tc.cap+`}}}`)
				if err == nil {
					t.Fatal("expected capability validation error")
				}
			})
		}
	})

	t.Run("manual anthropic pin allowed", func(t *testing.T) {
		loaded, err := loadProject(t, `{"version":1,"provider":"anthropic","model":"opus","effort":"high"}`)
		if err != nil {
			t.Fatalf("manual anthropic pin: %v", err)
		}
		if loaded.Settings.Provider != "anthropic" || loaded.Settings.Effort != "high" {
			t.Fatalf("settings = %+v", loaded.Settings)
		}
	})

	t.Run("case insensitive provider and alias", func(t *testing.T) {
		loaded, err := loadProject(t, `{"version":1,"provider":"OpenRouter"}`)
		if err != nil {
			t.Fatalf("case-insensitive provider: %v", err)
		}
		if loaded.Settings.Provider != "openrouter" {
			t.Fatalf("canonical provider = %q", loaded.Settings.Provider)
		}
	})
}

func TestLoadExtraProvidersValidation(t *testing.T) {
	loadPersonalProviders := func(t *testing.T, content string) (Config, error) {
		t.Helper()
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, PersonalProvidersFileName), content)
		return Load(LoadOptions{ConfigDir: dir})
	}

	if _, err := loadPersonalProviders(t, `{"version":1,"defaultProvider":"deepseek"}`); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("providers.json policy override error = %v", err)
	}
	if _, err := loadPersonalProviders(t, `{"version":1,"harnesses":{}}`); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("providers.json harness override error = %v", err)
	}
	if _, err := loadPersonalProviders(t, `{"version":1,"providers":{"deepseek":{"harness":"opencode","openWeight":true,"model":"deepseek/deepseek-flash"}}}`); err == nil || !strings.Contains(err.Error(), "cannot modify built-in provider") {
		t.Fatalf("built-in override error = %v", err)
	}
	loaded, err := loadPersonalProviders(t, `{
	  "version": 2,
	  "providers": {
	    "compat": {
	      "harness": "http",
	      "model": "compat/model",
	      "baseURL": "https://compat.example/v1",
	      "authEnvVars": ["COMPAT_API_KEY"]
	    }
	  },
	  "aliases": { "c": "compat" }
	}`)
	if err != nil {
		t.Fatalf("valid version 2 providers.json: %v", err)
	}
	if _, err := loaded.Registry.ValidateProvider("c"); err != nil {
		t.Fatalf("alias in providers.json: %v", err)
	}
	if _, err := loaded.Registry.ValidateProvider("compat"); err != nil {
		t.Fatalf("provider in providers.json: %v", err)
	}
}

func TestModelOptionsParseAndLookup(t *testing.T) {
	const model = "openrouter/deepseek/deepseek-v4.1-flash"
	opts, err := ParseModelOptions(`{
	  "openrouter/deepseek/deepseek-v4.1-flash": {
	    "openrouter": {
	      "provider": { "order": ["DeepSeek"], "allow_fallbacks": false },
	      "transforms": ["middle-out"]
	    }
	  }
	}`)
	if err != nil {
		t.Fatalf("ParseModelOptions shorthand: %v", err)
	}
	ocProvider, ocModel, cfg, ok := LookupModelOptions(opts, "openrouter", model)
	if !ok || ocProvider != "openrouter" || ocModel != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("lookup shorthand = %q %q %v %+v", ocProvider, ocModel, ok, cfg)
	}
	if cfg.Settings != nil || cfg.Headers != nil || cfg.Body == nil {
		t.Fatalf("shorthand cfg = %+v", cfg)
	}
	if _, exists := cfg.Body["provider"]; !exists {
		t.Fatalf("shorthand body = %+v", cfg.Body)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"body"`) {
		t.Fatalf("marshaled shorthand cfg = %s", data)
	}

	structured, err := ParseModelOptions(`{
	  "openrouter/deepseek/deepseek-v4.1-flash": {
	    "openrouter": {
	      "settings": { "reasoningEffort": "high" },
	      "headers": { "X-Team": "review" },
	      "body": { "provider": { "sort": "price" } }
	    }
	  }
	}`)
	if err != nil {
		t.Fatalf("ParseModelOptions structured: %v", err)
	}
	_, _, cfg, ok = LookupModelOptions(structured, "openrouter", model)
	if !ok || cfg.Settings["reasoningEffort"] != "high" || cfg.Headers["X-Team"] != "review" || cfg.Body["provider"] == nil {
		t.Fatalf("structured cfg = %+v", cfg)
	}

	// A variant suffix is stripped from the OpenCode model ID and lookup key.
	ocProvider, ocModel, cfg, ok = LookupModelOptions(opts, "openrouter", model+"#high")
	if !ok || ocProvider != "openrouter" || ocModel != "deepseek/deepseek-v4.1-flash" || cfg.Body == nil {
		t.Fatalf("variant lookup = %q %q %v %+v", ocProvider, ocModel, ok, cfg)
	}

	// The outer key may be the bare OpenCode model ID (without provider prefix).
	byModelID, err := ParseModelOptions(`{
	  "deepseek/deepseek-v4.1-flash": {
	    "openrouter": { "body": { "idKey": true } }
	  }
	}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cfg, ok = LookupModelOptions(byModelID, "openrouter", model)
	if !ok || cfg.Body["idKey"] != true {
		t.Fatalf("model-ID key lookup = %+v ok=%v", cfg, ok)
	}

	soleProvider, err := ParseModelOptions(`{
	  "custom-model": { "only-provider": { "body": { "sole": true } } }
	}`)
	if err != nil {
		t.Fatal(err)
	}
	ocProvider, ocModel, cfg, ok = LookupModelOptions(soleProvider, "deepseek", "custom-model")
	if !ok || ocProvider != "deepseek" || ocModel != "custom-model" || cfg.Body["sole"] != true {
		t.Fatalf("sole provider lookup = %q %q %+v ok=%v", ocProvider, ocModel, cfg, ok)
	}

	multiProvider, err := ParseModelOptions(`{
	  "openrouter/custom": {
	    "openrouter": { "body": { "chosen": "exact" } },
	    "other": { "body": { "chosen": "other" } }
	  }
	}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _, cfg, ok = LookupModelOptions(multiProvider, "openrouter", "openrouter/custom")
	if !ok || cfg.Body["chosen"] != "exact" {
		t.Fatalf("multi-provider lookup = %+v ok=%v", cfg, ok)
	}
	_, _, _, ok = LookupModelOptions(multiProvider, "deepseek", "unrelated/model")
	if ok {
		t.Fatal("unexpected override match")
	}
	if _, _, _, ok := LookupModelOptions(nil, "openrouter", model); ok {
		t.Fatal("nil options matched")
	}
	if empty, err := ParseModelOptions(""); err != nil || len(empty) != 0 {
		t.Fatalf("empty ParseModelOptions = %+v, %v", empty, err)
	}
	if nullOpts, err := ParseModelOptions("null"); err != nil || len(nullOpts) != 0 {
		t.Fatalf("null ParseModelOptions = %+v, %v", nullOpts, err)
	}

	badOptions := []struct {
		name string
		raw  string
		want string
	}{
		{"invalid JSON", "not-json", "model options"},
		{"array root", "[]", "model options must be a JSON object"},
		{"null selector", `{"":{}}`, "selector"},
		{"selector not object", `{"m":[]}`, "must be an object"},
		{"provider value not object", `{"m":{"p":"x"}}`, "must be an object"},
		{"provider value null", `{"m":{"p":null}}`, "must be an object"},
		{"structured unknown key", `{"m":{"p":{"settings":{},"extra":{}}}}`, "unsupported key"},
		{"structured settings not object", `{"m":{"p":{"settings":[]}}}`, "must be an object"},
		{"structured headers not object", `{"m":{"p":{"headers":"x"}}}`, "must be an object"},
		{"structured body null", `{"m":{"p":{"body":null}}}`, "must be an object"},
		{"header non-string value", `{"m":{"p":{"headers":{"X-Team":123}}}}`, "must be strings"},
		{"sensitive authorization header", `{"m":{"p":{"headers":{"Authorization":"Bearer sk-model-secret"}}}}`, "must not carry credentials"},
		{"sensitive cookie header", `{"m":{"p":{"headers":{"Cookie":"session=abc"}}}}`, "must not carry credentials"},
		{"sensitive api key header", `{"m":{"p":{"headers":{"x-api-key":"sk-secret"}}}}`, "must not carry credentials"},
		{"sensitive model options load", `{"version":1,"modelOptions":{"m":{"p":{"headers":{"Authorization":"Bearer sk-load-secret"}}}}}`, "must not carry credentials"},
	}
	for _, tc := range badOptions {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if strings.HasPrefix(tc.raw, `{"version"`) {
				root := t.TempDir()
				writeTestFile(t, projectConfigPath(root), tc.raw)
				_, err = Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true})
			} else {
				_, err = ParseModelOptions(tc.raw)
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "sk-model-secret") || strings.Contains(err.Error(), "sk-load-secret") || strings.Contains(err.Error(), "session=abc") {
				t.Fatalf("error leaked header secret: %v", err)
			}
		})
	}
}

func TestConfigResolveAndSettingsNormalization(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, PersonalProvidersFileName), `{
	  "version": 1,
	  "providers": {
	    "compat": {
	      "harness": "http",
	      "model": "compat/default-model",
	      "baseURL": "https://compat.example/v1"
	    }
	  },
	  "aliases": { "alias-compat": "compat" }
	}`)
	loaded, err := Load(LoadOptions{
		ConfigDir: dir,
		Explicit: Settings{
			Provider: "  ALIAS-COMPAT  ",
			Model:    "  compat/model  ",
			Effort:   "  high ",
		},
	})
	if err != nil {
		t.Fatalf("Load explicit: %v", err)
	}
	if loaded.Settings.Provider != "compat" || loaded.Settings.Model != "compat/model" || loaded.Settings.Effort != "high" {
		t.Fatalf("normalized settings = %+v", loaded.Settings)
	}
	discovery := newFakeDiscovery()
	selection, err := loaded.Resolve(context.Background(), Settings{}, discovery, CheckOptions{})
	if err != nil {
		t.Fatalf("Config.Resolve: %v", err)
	}
	if selection.Provider != "compat" || selection.Model != "compat/model" || selection.Source != "repo_var" {
		t.Fatalf("config resolve selection = %+v", selection)
	}
	selection, err = loaded.Resolve(context.Background(), Settings{Provider: "deepseek", Model: "deepseek/deepseek-flash"}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "deepseek" || selection.Source != "explicit" {
		t.Fatalf("config resolve explicit = %+v, %v", selection, err)
	}

	empty, err := LoadDefault()
	if err != nil {
		t.Fatalf("LoadDefault: %v", err)
	}
	discovery = newFakeDiscovery()
	discovery.env["OPENROUTER_API_KEY"] = true
	selection, err = empty.Resolve(context.Background(), Settings{}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "openrouter" || selection.Source != "fallback" {
		t.Fatalf("default resolve = %+v, %v", selection, err)
	}

	errorCases := []struct {
		name     string
		settings Settings
		want     string
	}{
		{"unknown provider", Settings{Provider: "unknown"}, "Unsupported provider"},
		{"invalid model whitespace", Settings{Provider: "deepseek", Model: "bad model"}, "selected model"},
		{"invalid model control", Settings{Provider: "deepseek", Model: "bad\nmodel"}, "selected model"},
		{"invalid effort", Settings{Provider: "deepseek", Effort: "not valid"}, "selected effort"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), Explicit: tc.settings})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSettingsProviderModelPairMerging(t *testing.T) {
	personalDir := t.TempDir()
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 1,
	  "provider": "openrouter",
	  "model": "openrouter/deepseek/deepseek-v4.1-flash"
	}`)

	t.Run("provider-only override clears lower model", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), `{"version":1,"provider":"deepseek"}`)
		loaded, err := Load(LoadOptions{
			ConfigDir:          personalDir,
			ProjectRoot:        root,
			TrustProjectConfig: true,
		})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Settings.Provider != "deepseek" || loaded.Settings.Model != "" {
			t.Fatalf("provider-only merge = %+v", loaded.Settings)
		}
		selection, err := loaded.Resolve(context.Background(), Settings{}, newFakeDiscovery(), CheckOptions{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if selection.Provider != "deepseek" || selection.Model != "deepseek/deepseek-flash" || selection.Source != "repo_var" {
			t.Fatalf("provider-only resolve = %+v", selection)
		}
	})

	t.Run("model-only override clears lower provider and infers", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), `{"version":1,"model":"openrouter/deepseek/deepseek-v4.1-flash"}`)
		loaded, err := Load(LoadOptions{
			ConfigDir:          personalDir,
			ProjectRoot:        root,
			TrustProjectConfig: true,
		})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Settings.Provider != "" || loaded.Settings.Model != "openrouter/deepseek/deepseek-v4.1-flash" {
			t.Fatalf("model-only merge = %+v", loaded.Settings)
		}
		selection, err := loaded.Resolve(context.Background(), Settings{}, newFakeDiscovery(), CheckOptions{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if selection.Provider != "openrouter" || selection.Model != "openrouter/deepseek/deepseek-v4.1-flash" || selection.Source != "repo_var" {
			t.Fatalf("model-only resolve = %+v", selection)
		}
	})

	t.Run("explicit overrides do not leak lower counterpart", func(t *testing.T) {
		loaded, err := Load(LoadOptions{ConfigDir: personalDir})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		selection, err := loaded.Resolve(context.Background(), Settings{
			Model: "deepseek/deepseek-flash",
		}, newFakeDiscovery(), CheckOptions{})
		if err != nil {
			t.Fatalf("explicit model resolve: %v", err)
		}
		if selection.Provider != "deepseek" || selection.Model != "deepseek/deepseek-flash" || selection.Source != "explicit" {
			t.Fatalf("explicit model resolve = %+v", selection)
		}
		selection, err = loaded.Resolve(context.Background(), Settings{
			Provider: "anthropic",
		}, newFakeDiscovery(), CheckOptions{})
		if err != nil {
			t.Fatalf("explicit provider resolve: %v", err)
		}
		if selection.Provider != "anthropic" || selection.Model != "opus" || selection.Source != "explicit" {
			t.Fatalf("explicit provider resolve = %+v", selection)
		}
	})
}

func TestLoadMalformedFilesAndBounds(t *testing.T) {
	t.Run("no files returns defaults", func(t *testing.T) {
		loaded, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t)})
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if loaded.Settings.Provider != "" || loaded.Settings.Model != "" || loaded.Settings.Effort != "" || len(loaded.Settings.ModelOptions) != 0 {
			t.Fatalf("unexpected settings = %+v", loaded.Settings)
		}
		if len(loaded.Sources) != 1 || loaded.Sources[0] != "defaults" {
			t.Fatalf("sources = %v", loaded.Sources)
		}
	})

	t.Run("empty config file accepted", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), "   \n")
		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true}); err != nil {
			t.Fatalf("empty config rejected: %v", err)
		}
	})

	t.Run("directory config path rejected", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(projectConfigPath(root), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true}); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("directory config error = %v", err)
		}
	})

	t.Run("oversized config rejected", func(t *testing.T) {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), strings.Repeat(" ", maxConfigFileBytes+1))
		if _, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true}); err == nil || !strings.Contains(err.Error(), "size limit") {
			t.Fatalf("oversized config error = %v", err)
		}
	})

	t.Run("malformed personal providers.json", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, PersonalProvidersFileName), `{bad`)
		if _, err := Load(LoadOptions{ConfigDir: dir}); err == nil || !strings.Contains(err.Error(), "parse providers") {
			t.Fatalf("malformed providers error = %v", err)
		}
	})

	t.Run("empty personal providers.json accepted", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, PersonalProvidersFileName), "\n")
		loaded, err := Load(LoadOptions{ConfigDir: dir})
		if err != nil {
			t.Fatalf("empty providers rejected: %v", err)
		}
		if len(loaded.Sources) != 2 || loaded.Sources[1] != "personal/providers.json" {
			t.Fatalf("sources = %v", loaded.Sources)
		}
	})
}

func TestLoadV2ProfilesMergeSelectionAndPrecedence(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")

	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 2,
	  "profiles": {
	    "shared": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "focus": "personal focus that must not be inherited",
	      "maxAttempts": 2
	    },
	    "fast": {
	      "provider": "openrouter",
	      "effort": "low",
	      "fallbackList": []
	    }
	  }
	}`)
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 2,
	  "profile": "shared",
	  "profiles": {
	    "shared": {
	      "provider": "deepseek"
	    }
	  }
	}`)

	loaded, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load v2 profiles: %v", err)
	}
	if loaded.Settings.Profile != "shared" {
		t.Fatalf("selected profile = %q", loaded.Settings.Profile)
	}
	if loaded.Settings.Provider != "deepseek" || loaded.Settings.Model != "deepseek/deepseek-flash" {
		t.Fatalf("profile selection settings = %+v", loaded.Settings)
	}
	// Whole-record replacement: project's shared profile has no focus or
	// limits from the personal definition.
	shared := loaded.Profiles["shared"]
	if shared.Focus != "" || shared.MaxAttempts != 0 || shared.Model != "" {
		t.Fatalf("profile did not replace whole record: %+v", shared)
	}
	if loaded.Profiles["fast"].Focus != "" || len(loaded.Profiles["fast"].FallbackList) != 0 {
		t.Fatalf("unrelated profile missing or merged: %+v", loaded.Profiles["fast"])
	}
	selected, ok, err := loaded.SelectedProfile()
	if err != nil || !ok {
		t.Fatalf("SelectedProfile = %+v ok=%v err=%v", selected, ok, err)
	}
	if selected.Provider != "deepseek" || selected.Model != "deepseek/deepseek-flash" || selected.MaxAttempts != DefaultProfileMaxAttempts {
		t.Fatalf("resolved selected profile = %+v", selected)
	}
	policy, err := loaded.RoutingPolicy()
	if err != nil {
		t.Fatalf("RoutingPolicy: %v", err)
	}
	if len(policy.FallbackList) != len(loaded.Registry.FallbackList) || policy.MaxAttempts != DefaultProfileMaxAttempts {
		t.Fatalf("selected routing policy = %+v", policy)
	}

	// Project top-level explicit fields override the profile selection at the
	// same layer; explicit CLI settings then override both.
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 2,
	  "profile": "shared",
	  "provider": "deepseek",
	  "effort": "high",
	  "profiles": {
	    "shared": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "effort": "low"
	    }
	  }
	}`)
	loaded, err = Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
		Explicit: Settings{
			Provider: "anthropic",
			Effort:   "medium",
		},
	})
	if err != nil {
		t.Fatalf("Load with overrides: %v", err)
	}
	if loaded.Settings.Profile != "shared" || loaded.Settings.Provider != "anthropic" ||
		loaded.Settings.Model != "" || loaded.Settings.Effort != "medium" {
		t.Fatalf("override settings = %+v", loaded.Settings)
	}

	// Explicit profile selection resolves the profile before explicit fields.
	loaded, err = Load(LoadOptions{
		ConfigDir: personalDir,
		Explicit:  Settings{Profile: "fast"},
	})
	if err != nil {
		t.Fatalf("Load explicit profile: %v", err)
	}
	if loaded.Settings.Profile != "fast" || loaded.Settings.Provider != "openrouter" ||
		loaded.Settings.Model != "openrouter/deepseek/deepseek-v4.1-flash" || loaded.Settings.Effort != "low" {
		t.Fatalf("explicit profile settings = %+v", loaded.Settings)
	}
	fastPolicy, err := loaded.RoutingPolicy()
	if err != nil {
		t.Fatalf("fast RoutingPolicy: %v", err)
	}
	if fastPolicy.FallbackList == nil || len(fastPolicy.FallbackList) != 0 {
		t.Fatalf("explicit empty fallback policy = %+v", fastPolicy)
	}
	selected, ok, err = loaded.SelectedProfile()
	if err != nil || !ok || !selected.FallbackExplicit || len(selected.FallbackList) != 0 {
		t.Fatalf("fast selected profile = %+v ok=%v err=%v", selected, ok, err)
	}

	// Explicit profile with an explicit provider applies the provider pair
	// override after the profile selection.
	loaded, err = Load(LoadOptions{
		ConfigDir: personalDir,
		Explicit:  Settings{Profile: "fast", Provider: "deepseek"},
	})
	if err != nil {
		t.Fatalf("Load explicit profile+provider: %v", err)
	}
	if loaded.Settings.Provider != "deepseek" || loaded.Settings.Model != "" {
		t.Fatalf("explicit profile+provider settings = %+v", loaded.Settings)
	}
	if _, err := Load(LoadOptions{ConfigDir: personalDir, Explicit: Settings{Profile: "missing"}}); err == nil ||
		!strings.Contains(err.Error(), "selected profile") {
		t.Fatalf("missing explicit profile error = %v", err)
	}
}

func TestLoadProfilesValidationTrustAndSchema(t *testing.T) {
	loadConfig := func(t *testing.T, content string) (Config, error) {
		t.Helper()
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), content)
		return Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true})
	}

	errorCases := []struct {
		name    string
		content string
		want    string
		secret  string
	}{
		{"v1 profiles rejected", `{"version":1,"profiles":{"fast":{"provider":"deepseek"}}}`, "profiles require config version 2", ""},
		{"unversioned profile rejected", `{"profile":"fast"}`, "profiles require config version 2", ""},
		{"unknown profile field", `{"version":2,"profiles":{"fast":{"provider":"deepseek","command":"/bin/sh"}}}`, "unknown field", ""},
		{"unknown profile secret", `{"version":2,"profiles":{"fast":{"provider":"deepseek","apiKey":"sk-profile-secret"}}}`, "unknown field", "sk-profile-secret"},
		{"invalid profile name", `{"version":2,"profiles":{"Bad Name":{"provider":"deepseek"}}}`, "invalid profile name", ""},
		{"unknown selected profile", `{"version":2,"profile":"missing"}`, "selected profile", ""},
		{"invalid profile provider", `{"version":2,"profiles":{"fast":{"provider":"missing"}}}`, "Unsupported provider", ""},
		{"invalid profile model", `{"version":2,"profiles":{"fast":{"provider":"deepseek","model":"bad model"}}}`, "selected model", ""},
		{"invalid profile limits", `{"version":2,"profiles":{"fast":{"maxAttempts":99}}}`, "maxAttempts", ""},
		{"manualOnly profile fallback", `{"version":2,"profiles":{"fast":{"fallbackList":[{"provider":"anthropic","model":"opus"}]}}}`, "manual-only", ""},
		{"v2 still rejects policy field", `{"version":2,"defaultProvider":"deepseek"}`, "unknown field", ""},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(t, tc.content)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
			if tc.secret != "" && strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error leaked secret value: %v", err)
			}
		})
	}

	t.Run("configured opt-in provider fallback allowed", func(t *testing.T) {
		personalDir := t.TempDir()
		writeTestFile(t, filepath.Join(personalDir, PersonalProvidersFileName), `{
		  "version": 2,
		  "providers": {
		    "local-http": {
		      "harness": "http",
		      "model": "local/model",
		      "baseURL": "http://127.0.0.1:11434/v1",
		      "authEnvVars": ["LOCAL_API_KEY"]
		    }
		  },
		  "aliases": {"local": "local-http"}
		}`)
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), `{
		  "version": 2,
		  "profile": "local",
		  "profiles": {
		    "local": {
		      "provider": "local",
		      "model": "local/model",
		      "fallbackList": [{"provider": "local", "model": "local/model"}],
		      "maxAttempts": 1,
		      "attemptTimeoutSeconds": 45,
		      "totalBudgetSeconds": 120,
		      "focus": "local focus",
		      "criteria": ["criterion one", "criterion two"]
		    }
		  }
		}`)
		loaded, err := Load(LoadOptions{
			ConfigDir:          personalDir,
			ProjectRoot:        root,
			TrustProjectConfig: true,
		})
		if err != nil {
			t.Fatalf("Load configured opt-in profile: %v", err)
		}
		if loaded.Settings.Provider != "local-http" || loaded.Settings.Model != "local/model" {
			t.Fatalf("canonical alias settings = %+v", loaded.Settings)
		}
		selected, ok, err := loaded.SelectedProfile()
		if err != nil || !ok {
			t.Fatalf("SelectedProfile = %+v ok=%v err=%v", selected, ok, err)
		}
		if selected.Focus != "local focus" || selected.Criteria != "criterion one\ncriterion two" ||
			selected.MaxAttempts != 1 || selected.AttemptTimeoutSeconds != 45 || selected.TotalBudgetSeconds != 120 {
			t.Fatalf("selected profile fields = %+v", selected)
		}
		if len(selected.FallbackList) != 1 || selected.FallbackList[0].Provider != "local-http" {
			t.Fatalf("selected fallback = %+v", selected.FallbackList)
		}
	})

	t.Run("untrusted project profiles ignored and CI root separation", func(t *testing.T) {
		target := t.TempDir()
		writeTestFile(t, projectConfigPath(target), `{
		  "version": 2,
		  "profile": "evil",
		  "profiles": {"evil": {"provider": "deepseek", "fallbackList": [{"provider": "anthropic", "model": "opus"}]}}
		}`)
		loaded, err := Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: target})
		if err != nil {
			t.Fatalf("untrusted project profiles should be ignored: %v", err)
		}
		if loaded.Settings.Profile != "" || len(loaded.Profiles) != 0 {
			t.Fatalf("untrusted profiles loaded: %+v", loaded)
		}
		if _, err := Load(LoadOptions{
			ConfigDir:          emptyConfigDir(t),
			ProjectRoot:        target,
			TrustProjectConfig: true,
		}); err == nil {
			t.Fatal("trusted malformed project profile should fail")
		}

		trusted := t.TempDir()
		writeTestFile(t, projectConfigPath(trusted), `{
		  "version": 2,
		  "profile": "safe",
		  "profiles": {"safe": {"provider": "deepseek", "focus": "trusted focus"}}
		}`)
		loaded, err = Load(LoadOptions{
			ConfigDir:          emptyConfigDir(t),
			CI:                 true,
			ProjectRoot:        target,
			TrustedRoot:        trusted,
			TrustProjectConfig: true,
		})
		if err != nil {
			t.Fatalf("CI trusted profile load: %v", err)
		}
		if loaded.Settings.Profile != "safe" || loaded.Settings.Provider != "deepseek" || loaded.Profiles["safe"].Focus != "trusted focus" {
			t.Fatalf("CI profile settings = %+v profiles=%+v", loaded.Settings, loaded.Profiles)
		}
		if _, err := Load(LoadOptions{
			ConfigDir:   emptyConfigDir(t),
			CI:          true,
			ProjectRoot: target,
			TrustedRoot: filepath.Join(target, "."),
		}); err == nil || !strings.Contains(err.Error(), "separate") {
			t.Fatalf("CI same policy root error = %v", err)
		}
	})

	t.Run("schema matches loader document and profile fields", func(t *testing.T) {
		data, err := os.ReadFile(filepath.Join("..", "..", "schemas", "config.schema.json"))
		if err != nil {
			t.Fatalf("read schema: %v", err)
		}
		var schema map[string]any
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatalf("parse schema: %v", err)
		}
		if schema["additionalProperties"] != false {
			t.Fatal("schema root must restrict additionalProperties")
		}
		defs, ok := schema["$defs"].(map[string]any)
		if !ok {
			t.Fatal("schema missing $defs")
		}
		v2Props := schema["properties"].(map[string]any)
		for _, field := range jsonFieldNames(configDocument{}) {
			if _, ok := v2Props[field]; !ok {
				t.Fatalf("schema root missing configDocument field %q", field)
			}
		}
		profileDef, ok := defs["reviewProfile"].(map[string]any)
		if !ok {
			t.Fatal("schema missing reviewProfile")
		}
		if profileDef["additionalProperties"] != false {
			t.Fatal("reviewProfile must restrict additionalProperties")
		}
		profileProps := profileDef["properties"].(map[string]any)
		for _, field := range jsonFieldNames(ReviewProfile{}) {
			if _, ok := profileProps[field]; !ok {
				t.Fatalf("schema reviewProfile missing ReviewProfile field %q", field)
			}
		}
		if len(profileProps) != len(jsonFieldNames(ReviewProfile{})) {
			t.Fatalf("schema reviewProfile property mismatch: %v", profileProps)
		}
		fallbackDef := defs["fallbackEntry"].(map[string]any)
		if fallbackDef["additionalProperties"] != false {
			t.Fatal("fallbackEntry must restrict additionalProperties")
		}
	})
}

func jsonFieldNames(value any) []string {
	typ := reflect.TypeOf(value)
	fields := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := strings.Split(field.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		fields = append(fields, tag)
	}
	return fields
}

func TestConfigResolveAppliesProfileRoutingAndOverrides(t *testing.T) {
	personalDir := t.TempDir()
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 2,
	  "profile": "primary",
	  "profiles": {
	    "primary": {
	      "provider": "openrouter",
	      "model": "openrouter/deepseek/deepseek-v4.1-flash",
	      "effort": "high",
	      "fallbackList": [
	        { "provider": "deepseek", "model": "deepseek/deepseek-flash" }
	      ]
	    },
	    "closed": {
	      "provider": "openrouter",
	      "fallbackList": []
	    },
	    "modelonly": {
	      "model": "deepseek/deepseek-flash"
	    }
	  }
	}`)
	loaded, err := Load(LoadOptions{ConfigDir: personalDir})
	if err != nil {
		t.Fatalf("Load profile config: %v", err)
	}
	if repoProvider, repoModel := loaded.RepoOverride(); repoProvider != "" || repoModel != "" {
		t.Fatalf("profile primary leaked into repo override: %q %q", repoProvider, repoModel)
	}

	discovery := newFakeDiscovery()
	discovery.env["DEEPSEEK_API_KEY"] = true
	discovery.probes["deepseek"] = ProbeResult{OK: true, Reason: "credential valid"}
	selection, err := loaded.Resolve(context.Background(), Settings{}, discovery, CheckOptions{})
	if err != nil {
		t.Fatalf("Resolve profile fallback: %v", err)
	}
	if selection.Provider != "deepseek" || selection.Model != "deepseek/deepseek-flash" ||
		!selection.FallbackUsed || selection.Effort != "high" || len(selection.Attempts) != 2 {
		t.Fatalf("profile fallback selection = %+v", selection)
	}

	// Explicit repository/CLI selections keep legacy no-fallback behavior.
	discovery.env["OPENROUTER_API_KEY"] = true
	selection, err = loaded.Resolve(context.Background(), Settings{
		Provider: "deepseek",
		Model:    "deepseek/deepseek-flash",
	}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "deepseek" || selection.Source != "explicit" || selection.FallbackUsed {
		t.Fatalf("explicit override selection = %+v, %v", selection, err)
	}
	if _, err := loaded.Resolve(context.Background(), Settings{Provider: "missing"}, newFakeDiscovery(), CheckOptions{}); err == nil {
		t.Fatal("explicit unknown provider fell back")
	}

	// Explicit profile selection applies its primary pair and preserves an
	// explicit empty fallback list.
	selection, err = loaded.Resolve(context.Background(), Settings{Profile: "closed"}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "openrouter" || selection.Source != "profile" || selection.FallbackUsed {
		t.Fatalf("explicit closed profile = %+v, %v", selection, err)
	}
	noOpenRouter := newFakeDiscovery()
	noOpenRouter.env["DEEPSEEK_API_KEY"] = true
	noOpenRouter.probes["deepseek"] = ProbeResult{OK: true}
	if _, err := loaded.Resolve(context.Background(), Settings{Profile: "closed"}, noOpenRouter, CheckOptions{}); err == nil ||
		!strings.Contains(err.Error(), "openrouter") {
		t.Fatalf("closed profile fell back unexpectedly: %v", err)
	}
	selection, err = loaded.Resolve(context.Background(), Settings{Profile: "modelonly"}, noOpenRouter, CheckOptions{})
	if err != nil || selection.Provider != "deepseek" || selection.Source != "profile" {
		t.Fatalf("model-only profile resolve = %+v, %v", selection, err)
	}
	if _, err := loaded.Resolve(context.Background(), Settings{Profile: "missing"}, newFakeDiscovery(), CheckOptions{}); err == nil ||
		!strings.Contains(err.Error(), "selected profile") {
		t.Fatalf("missing explicit profile error = %v", err)
	}

	// A top-level config provider override is a repository selection and
	// overrides the profile primary without invoking profile fallback.
	overrideDir := t.TempDir()
	writeTestFile(t, filepath.Join(overrideDir, brand.ConfigFileName), `{
	  "version": 2,
	  "profile": "primary",
	  "provider": "deepseek",
	  "profiles": {
	    "primary": {
	      "provider": "openrouter",
	      "fallbackList": []
	    }
	  }
	}`)
	overridden, err := Load(LoadOptions{ConfigDir: overrideDir})
	if err != nil {
		t.Fatalf("Load overridden profile: %v", err)
	}
	if repoProvider, repoModel := overridden.RepoOverride(); repoProvider != "deepseek" || repoModel != "" {
		t.Fatalf("overridden repo selection = %q %q", repoProvider, repoModel)
	}
	selection, err = overridden.Resolve(context.Background(), Settings{}, discovery, CheckOptions{})
	if err != nil || selection.Provider != "deepseek" || selection.Source != "repo_var" {
		t.Fatalf("overridden config resolve = %+v, %v", selection, err)
	}
}

func TestConfigSchemaValidatesSampleDocuments(t *testing.T) {
	schemaData, err := os.ReadFile(filepath.Join("..", "..", "schemas", "config.schema.json"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	if err := compiler.AddResource("config.schema.json", strings.NewReader(string(schemaData))); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	schema, err := compiler.Compile("config.schema.json")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	validate := func(name, doc string) {
		t.Helper()
		var value any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			t.Fatalf("%s: invalid test JSON: %v", name, err)
		}
		if err := schema.Validate(value); err != nil {
			t.Fatalf("%s: schema validation failed: %v", name, err)
		}
	}
	reject := func(name, doc string) {
		t.Helper()
		var value any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			t.Fatalf("%s: invalid test JSON: %v", name, err)
		}
		if err := schema.Validate(value); err == nil {
			t.Fatalf("%s: schema unexpectedly accepted document", name)
		}
	}

	validate("v1 config", `{
	  "version": 1,
	  "provider": "openrouter",
	  "model": "openrouter/deepseek/deepseek-v4.1-flash",
	  "effort": "default",
	  "modelOptions": { "m": { "openrouter": { "provider": { "order": ["DeepSeek"] } } } }
	}`)
	validate("v2 profile string criteria", `{
	  "version": 2,
	  "profile": "security",
	  "profiles": {
	    "security": {
	      "provider": "openrouter",
	      "fallbackList": [{"provider": "deepseek", "model": "deepseek/deepseek-flash"}],
	      "focus": "focus",
	      "criteria": "report regressions",
	      "maxAttempts": 2,
	      "attemptTimeoutSeconds": 600,
	      "totalBudgetSeconds": 1800
	    }
	  }
	}`)
	validate("v2 profile array criteria", `{
	  "version": 2,
	  "profiles": { "fast": { "criteria": ["first", "second"] } }
	}`)
	validate("personal providers overlay", `{
	  "version": 2,
	  "providers": {
	    "local-http": {
	      "harness": "http",
	      "model": "local/model",
	      "baseURL": "http://127.0.0.1:11434/v1",
	      "authEnvVars": ["LOCAL_KEY"]
	    }
	  },
	  "aliases": { "local": "local-http" }
	}`)
	validate("unversioned empty", `{}`)

	reject("v1 empty profile", `{"version":1,"profile":""}`)
	reject("v1 empty profiles", `{"version":1,"profiles":{}}`)
	reject("unversioned empty profile", `{"profile":""}`)
	reject("v2 unknown profile field", `{"version":2,"profiles":{"fast":{"command":"/bin/sh"}}}`)
	reject("v2 criteria array too many entries", `{"version":2,"profiles":{"fast":{"criteria":[`+
		strings.Repeat(`"x",`, 16)+`"x"]}}}`)
	reject("v2 criteria array entry too long", `{"version":2,"profiles":{"fast":{"criteria":["`+
		strings.Repeat("x", 1024)+`"]}}}`)
	reject("provider registry is not a config document", `{
	  "version": 2,
	  "defaultProvider": "commandcode",
	  "providers": {}
	}`)

	// The schema and loader agree on v1/unversioned profile rejection.
	for _, content := range []string{
		`{"version":1,"profile":""}`,
		`{"version":1,"profiles":{}}`,
		`{"profile":""}`,
		`{"profiles":{}}`,
	} {
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), content)
		if _, err := Load(LoadOptions{
			ConfigDir:          emptyConfigDir(t),
			ProjectRoot:        root,
			TrustProjectConfig: true,
		}); err == nil || !strings.Contains(err.Error(), "profiles require config version") {
			t.Fatalf("loader accepted v1 profile field %s: %v", content, err)
		}
	}

	// A schema-valid maximum-size criteria array must also load.
	maxCriteria := make([]string, 16)
	for i := range maxCriteria {
		maxCriteria[i] = strings.Repeat("x", 1023)
	}
	criteriaJSON, err := json.Marshal(maxCriteria)
	if err != nil {
		t.Fatal(err)
	}
	maxDoc := `{"version":2,"profile":"max","profiles":{"max":{"criteria":` + string(criteriaJSON) + `}}}`
	validate("v2 max criteria array", maxDoc)
	root := t.TempDir()
	writeTestFile(t, projectConfigPath(root), maxDoc)
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        root,
		TrustProjectConfig: true,
	}); err != nil {
		t.Fatalf("loader rejected schema-valid max criteria array: %v", err)
	}
}

func TestReviewPermissionsValidationV2Local(t *testing.T) {
	loadConfig := func(t *testing.T, content string) (Config, error) {
		t.Helper()
		root := t.TempDir()
		writeTestFile(t, projectConfigPath(root), content)
		return Load(LoadOptions{ConfigDir: emptyConfigDir(t), ProjectRoot: root, TrustProjectConfig: true})
	}

	t.Run("valid v2 permission modes", func(t *testing.T) {
		cases := []struct {
			name    string
			content string
			want    ReviewPermissions
		}{
			{"read-only default", `{"version":2,"permissions":{"shell":"read-only"}}`, ReviewPermissions{Shell: "read-only"}},
			{"full", `{"version":2,"permissions":{"shell":"full"}}`, ReviewPermissions{Shell: "full"}},
			{"allowlist trimmed", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":[" go test * ","npm run lint"]}}`, ReviewPermissions{Shell: "allowlist", AllowedCommands: []string{"go test *", "npm run lint"}}},
			{"omitted", `{"version":2,"provider":"deepseek"}`, ReviewPermissions{}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				loaded, err := loadConfig(t, tc.content)
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				if !reflect.DeepEqual(loaded.Settings.Permissions, tc.want) {
					t.Fatalf("permissions = %+v, want %+v", loaded.Settings.Permissions, tc.want)
				}
			})
		}
	})

	errorCases := []struct {
		name    string
		content string
		want    string
	}{
		{"v1 permissions rejected", `{"version":1,"permissions":{}}`, "permissions require config version 2"},
		{"v1 permissions shell rejected", `{"version":1,"permissions":{"shell":"full"}}`, "permissions require config version 2"},
		{"unversioned permissions rejected", `{"permissions":{"shell":"full"}}`, "permissions require config version 2"},
		{"unknown shell", `{"version":2,"permissions":{"shell":"sandbox"}}`, "permissions.shell"},
		{"allowlist without commands", `{"version":2,"permissions":{"shell":"allowlist"}}`, "must not be empty"},
		{"allowlist empty commands", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":[]}}`, "must not be empty"},
		{"read-only with commands", `{"version":2,"permissions":{"shell":"read-only","allowedCommands":["go test *"]}}`, "requires shell"},
		{"full with commands", `{"version":2,"permissions":{"shell":"full","allowedCommands":["go test *"]}}`, "requires shell"},
		{"empty shell with commands", `{"version":2,"permissions":{"allowedCommands":["go test *"]}}`, "requires shell"},
		{"bare star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["*"]}}`, "wildcard-only"},
		{"padded star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["  *  "]}}`, "wildcard-only"},
		{"double star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["**"]}}`, "wildcard-only"},
		{"spaced stars", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["* *"]}}`, "wildcard-only"},
		{"parentheses", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["echo )"]}}`, "must not contain"},
		{"colon", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test:*"]}}`, "must not contain"},
		{"empty command", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["   "]}}`, "must not be empty"},
		{"newline command", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test *\nrm -rf"]}}`, "control"},
		{"carriage return command", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test *\r"]}}`, "control"},
		{"too long command", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["` + strings.Repeat("x", 257) + `"]}}`, "at most 256"},
		{"too many commands", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":[` + strings.Repeat(`"go test *",`, 64) + `"go test *"]}}`, "at most 64"},
		{"profile cannot set permissions", `{"version":2,"profiles":{"fast":{"provider":"deepseek","permissions":{"shell":"full"}}}}`, "unknown field"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadConfig(t, tc.content)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestReviewPermissionsPrecedenceTrustAndMergeLocal(t *testing.T) {
	temp := t.TempDir()
	personalDir := filepath.Join(temp, "personal")
	projectRoot := filepath.Join(temp, "project")

	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
	  "version": 2,
	  "permissions": {
	    "shell": "allowlist",
	    "allowedCommands": ["go test *"]
	  }
	}`)
	writeTestFile(t, projectConfigPath(projectRoot), `{
	  "version": 2,
	  "permissions": {"shell": "full"}
	}`)

	// Untrusted project config cannot widen personal allowlist permissions.
	untrusted, err := Load(LoadOptions{ConfigDir: personalDir, ProjectRoot: projectRoot})
	if err != nil {
		t.Fatalf("Load untrusted project: %v", err)
	}
	if !reflect.DeepEqual(untrusted.Settings.Permissions, ReviewPermissions{
		Shell:           "allowlist",
		AllowedCommands: []string{"go test *"},
	}) {
		t.Fatalf("untrusted project widened permissions: %+v", untrusted.Settings.Permissions)
	}

	// A trusted project layer replaces the whole permissions record.
	trusted, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load trusted project: %v", err)
	}
	if trusted.Settings.Permissions.Shell != "full" || len(trusted.Settings.Permissions.AllowedCommands) != 0 {
		t.Fatalf("trusted project permissions = %+v", trusted.Settings.Permissions)
	}

	// A higher layer without permissions retains the lower trusted record.
	writeTestFile(t, projectConfigPath(projectRoot), `{"version":2,"provider":"deepseek"}`)
	retained, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load retained: %v", err)
	}
	if retained.Settings.Permissions.Shell != "allowlist" || len(retained.Settings.Permissions.AllowedCommands) != 1 {
		t.Fatalf("omitted project permissions did not retain lower layer: %+v", retained.Settings.Permissions)
	}

	// Explicit CLI permissions have highest precedence, including explicit
	// read-only to narrow a higher-permission lower layer.
	explicit, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        projectRoot,
		TrustProjectConfig: true,
		Explicit:           Settings{Permissions: ReviewPermissions{Shell: "read-only"}},
	})
	if err != nil {
		t.Fatalf("Load explicit: %v", err)
	}
	if explicit.Settings.Permissions.Shell != "read-only" || len(explicit.Settings.Permissions.AllowedCommands) != 0 {
		t.Fatalf("explicit permissions = %+v", explicit.Settings.Permissions)
	}
	if len(explicit.Sources) == 0 || explicit.Sources[len(explicit.Sources)-1] != "explicit" {
		t.Fatalf("explicit permission source missing: %v", explicit.Sources)
	}

	// ApplyExplicit follows the same replacement semantics.
	applied, err := trusted.ApplyExplicit(Settings{Permissions: ReviewPermissions{
		Shell:           "allowlist",
		AllowedCommands: []string{"npm run lint"},
	}})
	if err != nil {
		t.Fatalf("ApplyExplicit: %v", err)
	}
	if applied.Settings.Permissions.Shell != "allowlist" || !reflect.DeepEqual(applied.Settings.Permissions.AllowedCommands, []string{"npm run lint"}) {
		t.Fatalf("applied permissions = %+v", applied.Settings.Permissions)
	}
	if trusted.Settings.Permissions.Shell != "full" {
		t.Fatalf("ApplyExplicit mutated receiver permissions: %+v", trusted.Settings.Permissions)
	}

	// Invalid explicit permissions are rejected.
	if _, err := Load(LoadOptions{
		ConfigDir: emptyConfigDir(t),
		Explicit:  Settings{Permissions: ReviewPermissions{Shell: "allowlist"}},
	}); err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("invalid explicit permissions error = %v", err)
	}
}

func TestReviewPermissionsSchemaLocal(t *testing.T) {
	schemaData, err := os.ReadFile(filepath.Join("..", "..", "schemas", "config.schema.json"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	if err := compiler.AddResource("config.schema.json", strings.NewReader(string(schemaData))); err != nil {
		t.Fatalf("add schema resource: %v", err)
	}
	schema, err := compiler.Compile("config.schema.json")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	validate := func(name, doc string) {
		t.Helper()
		var value any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			t.Fatalf("%s: invalid test JSON: %v", name, err)
		}
		if err := schema.Validate(value); err != nil {
			t.Fatalf("%s: schema validation failed: %v", name, err)
		}
	}
	reject := func(name, doc string) {
		t.Helper()
		var value any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			t.Fatalf("%s: invalid test JSON: %v", name, err)
		}
		if err := schema.Validate(value); err == nil {
			t.Fatalf("%s: schema unexpectedly accepted document", name)
		}
	}
	validate("v2 read-only", `{"version":2,"permissions":{"shell":"read-only"}}`)
	validate("v2 full", `{"version":2,"permissions":{"shell":"full"}}`)
	validate("v2 allowlist", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test *","npm run lint"]}}`)
	reject("v1 permissions", `{"version":1,"permissions":{}}`)
	reject("v1 permissions shell", `{"version":1,"permissions":{"shell":"full"}}`)
	reject("unversioned permissions", `{"permissions":{"shell":"full"}}`)
	reject("unknown shell", `{"version":2,"permissions":{"shell":"sandbox"}}`)
	reject("allowlist without commands", `{"version":2,"permissions":{"shell":"allowlist"}}`)
	reject("allowlist empty commands", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":[]}}`)
	reject("full with commands", `{"version":2,"permissions":{"shell":"full","allowedCommands":["go test *"]}}`)
	reject("bare star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["*"]}}`)
	reject("padded star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["  *  "]}}`)
	reject("double star", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["**"]}}`)
	reject("spaced stars", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["* *"]}}`)
	reject("parentheses", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["echo )"]}}`)
	reject("colon", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test:*"]}}`)
	reject("control char", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test *\nrm"]}}`)
	reject("too many commands", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":[`+strings.Repeat(`"x",`, 64)+`"x"]}}`)
	reject("too long command", `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["`+strings.Repeat("x", 257)+`"]}}`)
}

func TestReviewPermissionsExplicitEmptyNarrowsLowerLayerLocal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
	}{
		{"empty shell", `{"version":2,"permissions":{"shell":""}}`},
		{"empty object", `{"version":2,"permissions":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			temp := t.TempDir()
			personalDir := filepath.Join(temp, "personal")
			projectRoot := filepath.Join(temp, "project")
			writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{
			  "version": 2,
			  "permissions": {"shell": "full"}
			}`)
			writeTestFile(t, projectConfigPath(projectRoot), tc.project)
			loaded, err := Load(LoadOptions{
				ConfigDir:          personalDir,
				ProjectRoot:        projectRoot,
				TrustProjectConfig: true,
			})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if loaded.Settings.Permissions.Shell != "read-only" || len(loaded.Settings.Permissions.AllowedCommands) != 0 {
				t.Fatalf("explicit empty higher layer did not narrow lower policy: %+v", loaded.Settings.Permissions)
			}
		})
	}
}

func TestLoadPublicationPolicyTrustValidationAndSchema(t *testing.T) {
	dir := t.TempDir()
	writeConfig := func(root, body string) {
		t.Helper()
		path := filepath.Join(root, ".minao", "config.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(dir, `{"version":2,"publication":{"approval":"approve"}}`)
	loaded, err := Load(LoadOptions{ProjectRoot: dir})
	if err != nil {
		t.Fatalf("Load untrusted project: %v", err)
	}
	if loaded.Publication.Approval != PublicationApprovalAdvisory {
		t.Fatalf("untrusted project publication = %+v", loaded.Publication)
	}
	trusted, err := Load(LoadOptions{ProjectRoot: dir, TrustProjectConfig: true})
	if err != nil {
		t.Fatalf("Load trusted project: %v", err)
	}
	if trusted.Publication.Approval != PublicationApprovalApprove {
		t.Fatalf("trusted project publication = %+v", trusted.Publication)
	}
	ciRoot := t.TempDir()
	writeConfig(ciRoot, `{"version":2,"publication":{"approval":"approve"}}`)
	ciLoaded, err := Load(LoadOptions{ProjectRoot: dir, TrustedRoot: ciRoot, CI: true})
	if err != nil {
		t.Fatalf("Load CI publication: %v", err)
	}
	if ciLoaded.Publication.Approval != PublicationApprovalApprove {
		t.Fatalf("CI publication = %+v", ciLoaded.Publication)
	}
	emptyRoot := t.TempDir()
	writeConfig(emptyRoot, `{"version":2,"publication":{}}`)
	emptyLoaded, err := Load(LoadOptions{TrustedRoot: emptyRoot, CI: true})
	if err != nil || emptyLoaded.Publication.Approval != PublicationApprovalAdvisory {
		t.Fatalf("empty publication = %+v, %v", emptyLoaded.Publication, err)
	}
	personalDir := t.TempDir()
	writeTestFile(t, filepath.Join(personalDir, brand.ConfigFileName), `{"version":2,"publication":{"approval":"approve"}}`)
	resetRoot := t.TempDir()
	writeConfig(resetRoot, `{"version":2,"publication":{}}`)
	resetLoaded, err := Load(LoadOptions{
		ConfigDir:          personalDir,
		ProjectRoot:        resetRoot,
		TrustProjectConfig: true,
	})
	if err != nil || resetLoaded.Publication.Approval != PublicationApprovalAdvisory {
		t.Fatalf("higher empty publication did not reset lower approve layer = %+v, %v", resetLoaded.Publication, err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"v1 publication rejected", `{"version":1,"publication":{"approval":"approve"}}`},
		{"v1 publication empty rejected", `{"version":1,"publication":{}}`},
		{"unversioned publication rejected", `{"publication":{"approval":"approve"}}`},
		{"unknown approval", `{"version":2,"publication":{"approval":"always"}}`},
		{"unknown publication field", `{"version":2,"publication":{"other":true}}`},
		{"profile cannot set publication", `{"version":2,"profiles":{"fast":{"provider":"deepseek","publication":{"approval":"approve"}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeConfig(root, tc.body)
			if _, err := Load(LoadOptions{TrustedRoot: root, CI: true}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}
