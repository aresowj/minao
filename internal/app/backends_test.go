package app

import (
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/policy"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestNewBackendCatalogRegistersBuiltins(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	if catalog == nil {
		t.Fatal("NewBackendCatalog returned nil catalog")
	}
}

func claudeResolved(harnessName string) provider.ResolvedProvider {
	return provider.ResolvedProvider{
		Name:        "anthropic",
		HarnessName: harnessName,
		Provider: provider.Provider{
			Harness:     "claude",
			Model:       "opus",
			AuthEnvVars: []string{"ANTHROPIC_API_KEY"},
			ProbeEnvVar: "ANTHROPIC_API_KEY",
		},
		Harness: provider.Harness{
			Kind:       "cli",
			Binary:     "claude",
			InvokeMode: "claude-builtin-review",
			Capabilities: provider.Capabilities{
				MaxInputBytes:     4096,
				MaxTimeoutSeconds: 90,
			},
		},
	}
}

func opencodeResolved(harnessName string) provider.ResolvedProvider {
	return provider.ResolvedProvider{
		Name:        "opencode-go",
		HarnessName: harnessName,
		Provider: provider.Provider{
			Harness:          "opencode",
			Model:            "opencode-go/deepseek-v4.1-flash",
			AuthEnvVars:      []string{"OPENCODE_API_KEY"},
			CandidateEnvVars: []string{"OPENCODE_API_KEY"},
		},
		Harness: provider.Harness{
			Kind:              "cli",
			Binary:            "opencode",
			InvokeMode:        "opencode-run",
			InstallNpmPackage: "@opencode/cli",
			InstallNpmVersion: "2.4.2",
			TimeoutSeconds:    321,
			MaxSteps:          7,
			Capabilities: provider.Capabilities{
				MaxInputBytes:     2048,
				MaxTimeoutSeconds: 321,
			},
		},
	}
}

func codexResolved(harnessName string) provider.ResolvedProvider {
	return provider.ResolvedProvider{
		Name:        "codex-provider",
		HarnessName: harnessName,
		Provider: provider.Provider{
			Harness:     "codex",
			Model:       "gpt-5-codex",
			AuthEnvVars: []string{"CODEX_API_KEY"},
		},
		Harness: provider.Harness{
			Kind:           "cli",
			Binary:         "codex",
			InvokeMode:     "codex-exec",
			TimeoutSeconds: 120,
			Capabilities: provider.Capabilities{
				MaxInputBytes:     1024,
				MaxTimeoutSeconds: 120,
			},
		},
	}
}

func httpResolved(harnessName string) provider.ResolvedProvider {
	return provider.ResolvedProvider{
		Name:        "local-http",
		HarnessName: harnessName,
		Provider: provider.Provider{
			Harness:     "http",
			Model:       "good-model",
			BaseURL:     "https://example.test/v1",
			AuthEnvVars: []string{"LOCAL_HTTP_KEY"},
			ProbeEnvVar: "LOCAL_HTTP_KEY",
		},
		Harness: provider.Harness{
			Kind:           "http",
			InvokeMode:     "openai-http",
			TimeoutSeconds: 77,
			Capabilities: provider.Capabilities{
				MaxInputBytes:     8192,
				MaxTimeoutSeconds: 88,
			},
		},
	}
}

func testBuildOptions(lookup func(string) (string, bool)) backend.BuildOptions {
	return backend.BuildOptions{
		LookupEnv: lookup,
		SourceEnv: []string{},
		Home:      "/home/reviewer",
		PathEnv:   "/usr/bin",
	}
}

func fixedGrant() policy.FixGrant {
	return policy.FixGrant{
		AllowFix: true,
		HeadRef:  "feature/fix",
		BaseRef:  "main",
		HeadOID:  strings.Repeat("a", 40),
	}
}

func TestBuiltinTranslationsMetadataAndAliases(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	lookup := func(name string) (string, bool) {
		if name == "ANTHROPIC_API_KEY" || name == "OPENCODE_API_KEY" || name == "CODEX_API_KEY" || name == "LOCAL_HTTP_KEY" {
			return "test-secret", true
		}
		return "", false
	}
	opts := testBuildOptions(lookup)
	opts.AllowProfileAuth = true
	opts.FreshOpenCode = true
	opts.HTTPClient = nil

	cases := []struct {
		name       string
		rp         provider.ResolvedProvider
		wantID     string
		wantInput  int64
		wantMaxSec int
		opts       backend.BuildOptions
	}{
		{
			name:       "claude canonical",
			rp:         claudeResolved("claude"),
			wantID:     "claude",
			wantInput:  4096,
			wantMaxSec: 90,
			opts:       opts,
		},
		{
			name:       "claude legacy invoke mode",
			rp:         claudeResolved("custom-claude"),
			wantID:     "claude",
			wantInput:  4096,
			wantMaxSec: 90,
			opts:       opts,
		},
		{
			name:       "opencode canonical",
			rp:         opencodeResolved("opencode"),
			wantID:     "opencode",
			wantInput:  2048,
			wantMaxSec: 321,
			opts:       opts,
		},
		{
			name:       "opencode legacy invoke mode",
			rp:         opencodeResolved("custom-opencode"),
			wantID:     "custom-opencode",
			wantInput:  2048,
			wantMaxSec: 321,
			opts:       opts,
		},
		{
			name:       "codex canonical",
			rp:         codexResolved("codex"),
			wantID:     "codex",
			wantInput:  1024,
			wantMaxSec: 120,
			opts:       opts,
		},
		{
			name:       "codex legacy invoke mode",
			rp:         codexResolved("custom-codex"),
			wantID:     "custom-codex",
			wantInput:  1024,
			wantMaxSec: 120,
			opts:       opts,
		},
		{
			name:       "http canonical",
			rp:         httpResolved("http"),
			wantID:     "http",
			wantInput:  8192,
			wantMaxSec: 88,
			opts:       opts,
		},
		{
			name:       "http legacy invoke mode",
			rp:         httpResolved("custom-http"),
			wantID:     "custom-http",
			wantInput:  8192,
			wantMaxSec: 88,
			opts:       opts,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			built, err := catalog.Build(tc.rp, tc.opts)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if got := built.ID(); got != tc.wantID {
				t.Fatalf("ID = %q, want %q", got, tc.wantID)
			}
			caps := built.Capabilities()
			if !caps.ReadOnly {
				t.Fatal("default capabilities must be read-only")
			}
			if caps.MaxInputBytes != tc.wantInput {
				t.Fatalf("MaxInputBytes = %d, want %d", caps.MaxInputBytes, tc.wantInput)
			}
			if caps.MaxTimeoutSeconds != tc.wantMaxSec {
				t.Fatalf("MaxTimeoutSeconds = %d, want %d", caps.MaxTimeoutSeconds, tc.wantMaxSec)
			}
		})
	}
}

func TestOpencodeInstallSkillsTranslation(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	opts := testBuildOptions(nil)
	opts.InstallSkills = true
	built, err := catalog.Build(opencodeResolved("opencode"), opts)
	if err != nil {
		t.Fatalf("Build with InstallSkills: %v", err)
	}
	if built.ID() != "opencode" {
		t.Fatalf("ID = %q, want opencode", built.ID())
	}
}

func TestFixGrantTranslation(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	opts := testBuildOptions(nil)
	opts.FixEnabled = true
	opts.FixGrant = fixedGrant()

	claudeBackend, err := catalog.Build(claudeResolved("claude"), opts)
	if err != nil {
		t.Fatalf("claude Build: %v", err)
	}
	if claudeBackend.Capabilities().ReadOnly {
		t.Fatal("claude with fix grant must not be read-only")
	}
	opencodeBackend, err := catalog.Build(opencodeResolved("opencode"), opts)
	if err != nil {
		t.Fatalf("opencode Build: %v", err)
	}
	if opencodeBackend.Capabilities().ReadOnly {
		t.Fatal("opencode with fix grant must not be read-only")
	}
	codexBackend, err := catalog.Build(codexResolved("codex"), opts)
	if err != nil {
		t.Fatalf("codex Build: %v", err)
	}
	if !codexBackend.Capabilities().ReadOnly {
		t.Fatal("codex backend must remain read-only")
	}
	httpBackend, err := catalog.Build(httpResolved("http"), opts)
	if err != nil {
		t.Fatalf("http Build: %v", err)
	}
	if !httpBackend.Capabilities().ReadOnly {
		t.Fatal("http backend must remain read-only")
	}
}

func TestConstructorErrorsAreClassified(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	opts := testBuildOptions(nil)

	claudeRP := claudeResolved("claude")
	claudeRP.Harness.Capabilities.MaxInputBytes = -1
	if _, err := catalog.Build(claudeRP, opts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("claude invalid limit = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}

	claudeFix := opts
	claudeFix.FixEnabled = true
	claudeFix.FixGrant = policy.FixGrant{AllowFix: true, HeadRef: "feature", HeadOID: "short"}
	if _, err := catalog.Build(claudeResolved("claude"), claudeFix); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("claude invalid fix grant = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}

	opencodeRP := opencodeResolved("opencode")
	opencodeRP.Harness.InstallNpmVersion = "latest"
	if _, err := catalog.Build(opencodeRP, opts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("opencode invalid npm version = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}

	codexRP := codexResolved("codex")
	codexRP.Harness.Capabilities.MaxInputBytes = -1
	if _, err := catalog.Build(codexRP, opts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("codex invalid limit = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}

	httpRP := httpResolved("http")
	httpRP.Provider.BaseURL = "ftp://example.test/v1"
	if _, err := catalog.Build(httpRP, opts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("http invalid base URL = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}
}

func TestHTTPModelSelection(t *testing.T) {
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	registry := &provider.Registry{
		DefaultProvider: "local-http",
		Providers: map[string]provider.Provider{
			"local-http": {
				Harness: "http", Model: "good-model", BaseURL: "https://example.test/v1",
			},
			"other-http": {
				Harness: "http", Model: "other-good-model", BaseURL: "https://other.test/v1",
			},
		},
	}
	rp := httpResolved("http")

	// A matching provider override selects the requested model; an invalid
	// model must fail constructor validation.
	badOpts := testBuildOptions(nil)
	badOpts.Registry = registry
	badOpts.ProviderOverride = "local-http"
	badOpts.ModelOverride = "bad model"
	if _, err := catalog.Build(rp, badOpts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("matching override invalid model = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}

	// A non-matching provider override falls back to the provider's model.
	fallbackOpts := testBuildOptions(nil)
	fallbackOpts.Registry = registry
	fallbackOpts.ProviderOverride = "other-http"
	fallbackOpts.ModelOverride = "bad model"
	built, err := catalog.Build(rp, fallbackOpts)
	if err != nil {
		t.Fatalf("non-matching override fallback Build: %v", err)
	}
	if built.ID() != "http" {
		t.Fatalf("ID = %q, want http", built.ID())
	}

	// Without a provider override, model inference selects the requested
	// model only when it belongs to this provider.
	inferredOpts := testBuildOptions(nil)
	inferredOpts.Registry = registry
	inferredOpts.ModelOverride = "local-http/bad model"
	if _, err := catalog.Build(rp, inferredOpts); err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("inferred invalid model = %v, class %q; want invalid_request", err, review.ErrorClassOf(err))
	}
}
