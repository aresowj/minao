package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func syntheticHarnessRegistry(t *testing.T) *provider.Registry {
	t.Helper()
	reg, err := provider.DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	reg.Harnesses["synthetic"] = provider.Harness{
		DisplayName:    "Synthetic",
		Kind:           "cli",
		Binary:         "synthetic",
		InvokeMode:     "synthetic-run",
		TimeoutSeconds: 30,
		Capabilities: review.Capabilities{
			ReadOnly:          true,
			NetworkAccess:     true,
			MaxInputBytes:     1 << 20,
			MaxTimeoutSeconds: 60,
		},
	}
	reg.Providers["synthetic"] = provider.Provider{
		DisplayName:      "Synthetic",
		Harness:          "synthetic",
		Model:            "synthetic/model",
		AuthEnvVars:      []string{"SYNTHETIC_API_KEY"},
		CandidateEnvVars: []string{"SYNTHETIC_API_KEY"},
	}
	if err := reg.Validate(); err != nil {
		t.Fatalf("synthetic registry validation: %v", err)
	}
	return reg
}

func writeFakeDoctorExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake executable: %v", err)
	}
	return path
}

func TestCLIInjectedCatalogFifthHarnessReachesExecute(t *testing.T) {
	reg := syntheticHarnessRegistry(t)
	var (
		factoryCalls int
		gotRP        provider.ResolvedProvider
		gotOpts      backend.BuildOptions
	)
	stub := &testBackend{id: "synthetic"}
	catalog, err := backend.NewCatalog(backend.Definition{
		ID:          "synthetic",
		InvokeModes: []string{"synthetic-run"},
		Factory: func(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
			factoryCalls++
			gotRP = rp
			gotOpts = opts
			return stub, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}

	opts := isolatedOptions(t, "SYNTHETIC_API_KEY=synthetic-key")
	opts.Config = &provider.Config{
		Registry: reg,
		Settings: provider.Settings{Provider: "synthetic", Model: "synthetic/model"},
	}
	opts.Discovery = newTestDiscovery(t, "SYNTHETIC_API_KEY")
	opts.BackendCatalog = catalog
	inputPath := filepath.Join(opts.WorkDir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	code, stdout, stderr := runCLIWithOptions(t, opts,
		"review", inputPath,
		"--provider", "synthetic",
		"--model", "synthetic/model",
		"--backend", "synthetic",
		"--format", "json",
	)
	if code != ExitSuccess {
		t.Fatalf("review with injected catalog = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if result := parseReviewJSON(t, stdout); result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	if factoryCalls != 1 || stub.callCount() != 1 {
		t.Fatalf("factory calls=%d execute calls=%d, want 1 and 1", factoryCalls, stub.callCount())
	}
	if gotRP.Name != "synthetic" || gotRP.HarnessName != "synthetic" {
		t.Fatalf("resolved provider = %+v", gotRP)
	}
	if gotOpts.ProviderOverride != "synthetic" || gotOpts.ModelOverride != "synthetic/model" {
		t.Fatalf("overrides = %q/%q", gotOpts.ProviderOverride, gotOpts.ModelOverride)
	}
	if gotOpts.Registry == nil || gotOpts.Config.Settings.Provider != "synthetic" || gotOpts.Config.Settings.Model != "synthetic/model" {
		t.Fatalf("config/registry not propagated: settings=%+v", gotOpts.Config.Settings)
	}
	if _, err := gotOpts.Registry.ValidateProvider("synthetic"); err != nil {
		t.Fatalf("injected registry lost provider: %v", err)
	}
	if gotOpts.TempParent != opts.TempParent || gotOpts.Home == "" || gotOpts.PathEnv == "" || len(gotOpts.SourceEnv) == 0 {
		t.Fatalf("host context = temp=%q home=%q path=%q source=%d",
			gotOpts.TempParent, gotOpts.Home, gotOpts.PathEnv, len(gotOpts.SourceEnv))
	}
	if value, ok := gotOpts.LookupEnv("SYNTHETIC_API_KEY"); !ok || value != "synthetic-key" {
		t.Fatalf("LookupEnv(SYNTHETIC_API_KEY) = %q, %v", value, ok)
	}
	if gotOpts.FixEnabled || gotOpts.AllowProfileAuth || gotOpts.FreshOpenCode || gotOpts.InstallSkills {
		t.Fatalf("default flags leaked into build options: %+v", gotOpts)
	}
}

func TestCLIBackendOverridePrecedenceOverCatalog(t *testing.T) {
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "sample.go")
	writeCLIFile(t, inputPath, "package sample\n")

	cases := []struct {
		name        string
		withFor     bool
		withMap     bool
		wantFor     int
		wantMap     int
		wantCatalog int
	}{
		{name: "BackendFor wins", withFor: true, withMap: true, wantFor: 1},
		{name: "Backends map wins", withMap: true, wantMap: 1},
		{name: "catalog fallback", wantCatalog: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := syntheticHarnessRegistry(t)
			catalogStub := &testBackend{id: "synthetic"}
			mapStub := &testBackend{id: "synthetic"}
			forStub := &testBackend{id: "synthetic"}
			var catalogCalls int
			catalog, err := backend.NewCatalog(backend.Definition{
				ID:          "synthetic",
				InvokeModes: []string{"synthetic-run"},
				Factory: func(provider.ResolvedProvider, backend.BuildOptions) (review.Backend, error) {
					catalogCalls++
					return catalogStub, nil
				},
			})
			if err != nil {
				t.Fatalf("NewCatalog: %v", err)
			}
			opts := isolatedOptions(t, "SYNTHETIC_API_KEY=synthetic-key")
			opts.Config = &provider.Config{
				Registry: reg,
				Settings: provider.Settings{Provider: "synthetic", Model: "synthetic/model"},
			}
			opts.WorkDir = dir
			opts.Discovery = newTestDiscovery(t, "SYNTHETIC_API_KEY")
			opts.BackendCatalog = catalog
			if tc.withMap {
				opts.Backends = map[string]review.Backend{"synthetic": mapStub}
			}
			if tc.withFor {
				opts.BackendFor = func(provider.ResolvedProvider) (review.Backend, error) {
					return forStub, nil
				}
			}
			code, stdout, stderr := runCLIWithOptions(t, opts,
				"review", inputPath,
				"--provider", "synthetic",
				"--model", "synthetic/model",
				"--format", "json",
			)
			if code != ExitSuccess {
				t.Fatalf("review = %d stderr=%q stdout=%q", code, stderr, stdout)
			}
			if forStub.callCount() != tc.wantFor {
				t.Fatalf("BackendFor calls = %d, want %d", forStub.callCount(), tc.wantFor)
			}
			if mapStub.callCount() != tc.wantMap {
				t.Fatalf("Backends calls = %d, want %d", mapStub.callCount(), tc.wantMap)
			}
			if catalogCalls != tc.wantCatalog {
				t.Fatalf("catalog calls = %d, want %d", catalogCalls, tc.wantCatalog)
			}
		})
	}
}

func TestCLIDoctorUsesInjectedCatalogAndMetadata(t *testing.T) {
	reg := syntheticHarnessRegistry(t)
	var (
		factoryCalls int
		gotOpts      backend.BuildOptions
	)
	stub := &testBackend{id: "synthetic"}
	catalog, err := backend.NewCatalog(backend.Definition{
		ID:          "synthetic",
		InvokeModes: []string{"synthetic-run"},
		Factory: func(rp provider.ResolvedProvider, opts backend.BuildOptions) (review.Backend, error) {
			factoryCalls++
			gotOpts = opts
			return stub, nil
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	opts := isolatedOptions(t, "SYNTHETIC_API_KEY=synthetic-key")
	opts.PathEnv = t.TempDir()
	writeFakeDoctorExecutable(t, opts.PathEnv, "synthetic")
	opts.Config = &provider.Config{
		Registry: reg,
		Settings: provider.Settings{Provider: "synthetic", Model: "synthetic/model"},
	}
	opts.Discovery = newTestDiscovery(t, "SYNTHETIC_API_KEY")
	opts.BackendCatalog = catalog

	code, stdout, stderr := runCLIWithOptions(t, opts, "doctor", "--provider", "synthetic", "--discovery-only", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	var report struct {
		Providers []struct {
			Provider     string `json:"provider"`
			Harness      string `json:"harness"`
			BinaryStatus string `json:"binaryStatus"`
			Model        string `json:"model"`
			ProbeStatus  string `json:"probeStatus"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor stdout is not JSON: %v\n%s", err, stdout)
	}
	if len(report.Providers) != 1 {
		t.Fatalf("doctor providers = %d, want 1", len(report.Providers))
	}
	entry := report.Providers[0]
	if entry.Provider != "synthetic" || entry.Harness != "synthetic" ||
		entry.BinaryStatus != "FOUND" || entry.Model != "synthetic/model" || entry.ProbeStatus != "SKIPPED" {
		t.Fatalf("doctor metadata = %+v", entry)
	}
	if factoryCalls != 1 {
		t.Fatalf("factory calls = %d, want 1", factoryCalls)
	}
	if gotOpts.ProviderOverride != "synthetic" || gotOpts.Registry == nil {
		t.Fatalf("doctor factory context = provider=%q registry=%v", gotOpts.ProviderOverride, gotOpts.Registry)
	}
	if _, err := gotOpts.Registry.ValidateProvider("synthetic"); err != nil {
		t.Fatalf("doctor registry lost synthetic provider: %v", err)
	}
}

func TestCLIDoctorProfileAuthAndBinaryOverride(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(profile, []byte(`{"oauthAccount":{"accessToken":"profile-secret-value"}}`), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	pathDir := t.TempDir()
	writeFakeDoctorExecutable(t, pathDir, "claude")
	overrideDir := t.TempDir()
	overrideBinary := writeFakeDoctorExecutable(t, overrideDir, "claude")

	discovery := newTestDiscovery(t)
	discovery.home = home
	discovery.exists[profile] = true

	baseOpts := isolatedOptions(t)
	baseOpts.Home = home
	baseOpts.PathEnv = pathDir
	baseOpts.Registry = nil
	baseOpts.Discovery = discovery

	// Profile auth is opt-in: the default must not accept the local profile.
	code, stdout, stderr := runCLIWithOptions(t, baseOpts,
		"doctor", "--provider", "anthropic", "--discovery-only", "--json")
	if code != ExitUnavailable {
		t.Fatalf("doctor without profile auth = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"probeStatus": "UNAUTHENTICATED"`) {
		t.Fatalf("doctor without profile auth did not report UNAUTHENTICATED: %s", stdout)
	}

	// MINAO_ALLOW_PROFILE_AUTH opts in to profile auth.
	allowOpts := baseOpts
	allowOpts.Environ = append(append([]string(nil), baseOpts.Environ...), "MINAO_ALLOW_PROFILE_AUTH=true")
	code, stdout, stderr = runCLIWithOptions(t, allowOpts,
		"doctor", "--provider", "anthropic", "--discovery-only", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor with profile auth = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if !strings.Contains(stdout, `"probeStatus": "SKIPPED"`) {
		t.Fatalf("doctor with profile auth did not complete local check: %s", stdout)
	}

	// MINAO_CLAUDE_BINARY overrides PATH resolution; an invalid override must
	// fail even though PATH still contains a valid claude executable.
	badOverride := allowOpts
	badOverride.Environ = append(append([]string(nil), allowOpts.Environ...), "MINAO_CLAUDE_BINARY="+filepath.Join(t.TempDir(), "missing-claude"))
	code, stdout, stderr = runCLIWithOptions(t, badOverride,
		"doctor", "--provider", "anthropic", "--discovery-only", "--json")
	if code != ExitUnavailable {
		t.Fatalf("doctor with missing binary override = %d stderr=%q stdout=%q", code, stderr, stdout)
	}

	// A valid override path is used for the local backend check.
	goodOverride := allowOpts
	goodOverride.Environ = append(append([]string(nil), allowOpts.Environ...), "MINAO_CLAUDE_BINARY="+overrideBinary)
	code, stdout, stderr = runCLIWithOptions(t, goodOverride,
		"doctor", "--provider", "anthropic", "--discovery-only", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor with binary override = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
}
