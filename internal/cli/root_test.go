package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

type testDiscovery struct {
	mu          sync.Mutex
	env         map[string]bool
	home        string
	exists      map[string]bool
	profileAuth map[string]bool
	probe       func(provider.ProbeRequest) provider.ProbeResult
}

func newTestDiscovery(t *testing.T, envNames ...string) *testDiscovery {
	t.Helper()
	env := make(map[string]bool)
	for _, name := range envNames {
		env[name] = true
	}
	return &testDiscovery{
		env:         env,
		home:        t.TempDir(),
		exists:      make(map[string]bool),
		profileAuth: make(map[string]bool),
	}
}

func (d *testDiscovery) HasEnv(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.env[name]
}

func (d *testDiscovery) HomeDir() (string, error) { return d.home, nil }

func (d *testDiscovery) Exists(path string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.exists[path]
}

func (d *testDiscovery) ProfileHasAuth(path, key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.profileAuth[path+"|"+key]
}

func (d *testDiscovery) Probe(ctx context.Context, request provider.ProbeRequest) provider.ProbeResult {
	d.mu.Lock()
	probe := d.probe
	d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return provider.ProbeResult{OK: false, Reason: "canceled"}
	}
	if probe != nil {
		return probe(request)
	}
	return provider.ProbeResult{OK: true, Reason: "test probe ok"}
}

func allAuthDiscovery(t *testing.T) *testDiscovery {
	return newTestDiscovery(t,
		"COMMANDCODE_API_KEY", "OPENCODE_API_KEY", "OPENROUTER_API_KEY",
		"DEEPSEEK_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY",
		"AI_GATEWAY_API_KEY",
	)
}

type testBackend struct {
	mu       sync.Mutex
	id       string
	caps     review.Capabilities
	doctor   func(context.Context, review.Model) error
	probe    func(context.Context, review.Model) error
	execute  func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error)
	calls    int
	requests []review.ExecutionRequest
}

func (b *testBackend) ID() string {
	if b.id == "" {
		return "opencode"
	}
	return b.id
}

func (b *testBackend) Capabilities() review.Capabilities {
	if b.caps.MaxInputBytes == 0 && b.caps.MaxTimeoutSeconds == 0 && len(b.caps.SupportedMediaTypes) == 0 {
		return review.Capabilities{
			ReadOnly:            true,
			NetworkAccess:       true,
			MaxInputBytes:       2 << 20,
			MaxTimeoutSeconds:   1200,
			SupportedMediaTypes: []string{"image/png", "image/jpeg", "image/webp"},
		}
	}
	return b.caps
}

func (b *testBackend) Doctor(ctx context.Context, model review.Model) error {
	if b.doctor != nil {
		return b.doctor(ctx, model)
	}
	return nil
}

func (b *testBackend) Probe(ctx context.Context, model review.Model) error {
	if b.probe != nil {
		return b.probe(ctx, model)
	}
	return nil
}

func (b *testBackend) Execute(ctx context.Context, request review.ExecutionRequest, observer review.Observer) (review.ExecutionResult, error) {
	b.mu.Lock()
	b.calls++
	b.requests = append(b.requests, request)
	b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return review.ExecutionResult{}, err
	}
	if b.execute != nil {
		return b.execute(ctx, request, observer)
	}
	return review.ExecutionResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictComment,
		Markdown: "## Review\n\nLooks fine.\n\nReview verdict: COMMENT\n",
	}, nil
}

func (b *testBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func (b *testBackend) captured() []review.ExecutionRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]review.ExecutionRequest(nil), b.requests...)
}

func isolatedOptions(t *testing.T, env ...string) Options {
	t.Helper()
	pathValue := os.Getenv("PATH")
	home := t.TempDir()
	configDir := filepath.Join(t.TempDir(), "config")
	environ := []string{
		"PATH=" + pathValue,
		"HOME=" + home,
		"MINAO_CONFIG_DIR=" + configDir,
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}
	environ = append(environ, env...)
	return Options{
		WorkDir:    t.TempDir(),
		Environ:    environ,
		TempParent: t.TempDir(),
	}
}

func runCLIWithOptions(t *testing.T, opts Options, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	opts.Stdout = &stdout
	opts.Stderr = &stderr
	if opts.Stdin == nil {
		opts.Stdin = strings.NewReader("")
	}
	code := Execute(context.Background(), args, opts, nil)
	return code, stdout.String(), stderr.String()
}

func TestNewAppPreservesExplicitlyEmptyEnvironment(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "host/repo")
	t.Setenv("GITHUB_TOKEN", "host-secret")

	app, err := NewApp(Options{Environ: []string{}}, nil)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	if env := app.Environ(); env == nil || len(env) != 0 {
		t.Fatalf("Environ() = %#v, want non-nil empty slice", env)
	}
	if env := app.environ(); env == nil || len(env) != 0 {
		t.Fatalf("environ() = %#v, want non-nil empty slice", env)
	}
	if got := app.Getenv("GITHUB_REPOSITORY"); got != "" {
		t.Fatalf("Getenv(GITHUB_REPOSITORY) = %q, want empty", got)
	}
	if got := app.Getenv("GITHUB_TOKEN"); got != "" {
		t.Fatalf("Getenv(GITHUB_TOKEN) = %q, want empty", got)
	}
}

func TestRootHelpVersionAndUnknownCommand(t *testing.T) {
	opts := isolatedOptions(t)
	code, stdout, stderr := runCLIWithOptions(t, opts, "--help")
	if code != ExitSuccess || !strings.Contains(stdout, "review") || stderr != "" {
		t.Fatalf("--help = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = runCLIWithOptions(t, opts, "--version")
	if code != ExitSuccess || stdout != "minao "+Version+"\n" || stderr != "" {
		t.Fatalf("--version = %d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, _, stderr = runCLIWithOptions(t, opts, "unknown-command")
	if code != ExitInvalid || stderr == "" {
		t.Fatalf("unknown command = %d stderr=%q", code, stderr)
	}
	code, stdout, _ = runCLIWithOptions(t, opts, "help", "review")
	if code != ExitSuccess || !strings.Contains(stdout, "--instructions") {
		t.Fatalf("help review = %d stdout=%q", code, stdout)
	}
}

func TestProvidersListsRegistryOffline(t *testing.T) {
	opts := isolatedOptions(t)
	code, stdout, stderr := runCLIWithOptions(t, opts, "providers", "--json")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("providers --json = %d stderr=%q", code, stderr)
	}
	var parsed providersOutput
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("providers stdout is not JSON: %v\n%s", err, stdout)
	}
	if parsed.DefaultProvider != "opencode" || len(parsed.Providers) != 8 {
		t.Fatalf("providers output = %+v", parsed)
	}
	for _, p := range parsed.Providers {
		if p.Name == "anthropic" && !p.ManualOnly {
			t.Fatalf("anthropic should be manual-only: %+v", p)
		}
	}
	code, stdout, _ = runCLIWithOptions(t, opts, "providers")
	if code != ExitSuccess || !strings.Contains(stdout, "commandcode") {
		t.Fatalf("providers markdown = %d stdout=%q", code, stdout)
	}
}

func TestConfigShowRedactsValues(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := `{"version":1,"provider":"deepseek","model":"deepseek/deepseek-flash","effort":"high","modelOptions":{"deepseek/deepseek-flash":{"deepseek":{"body":{"token":"super-secret-value"}}}}}`
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := isolatedOptions(t, "MINAO_CONFIG_DIR="+configDir)
	code, stdout, stderr := runCLIWithOptions(t, opts, "config", "show")
	if code != ExitSuccess || stderr != "" {
		t.Fatalf("config show = %d stderr=%q", code, stderr)
	}
	if strings.Contains(stdout, "super-secret-value") {
		t.Fatalf("config show leaked secret value:\n%s", stdout)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		t.Fatalf("config show is not JSON: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "personal/config.json") {
		t.Fatalf("config show missing source: %s", stdout)
	}
}

func stageDoctorBinaries(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	names := []string{"claude", "opencode"}
	if runtime.GOOS == "windows" {
		for _, name := range names {
			for _, ext := range []string{".exe", ".cmd"} {
				path := filepath.Join(dir, name+ext)
				if err := os.WriteFile(path, []byte("@echo off\r\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
		return dir
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDoctorJSONReportsAllProvidersWithFakeBackends(t *testing.T) {
	claudeBackend := &testBackend{id: "claude"}
	opencodeBackend := &testBackend{id: "opencode"}
	opts := isolatedOptions(t)
	opts.PathEnv = stageDoctorBinaries(t)
	opts.Discovery = allAuthDiscovery(t)
	opts.Backends = map[string]review.Backend{
		"claude":   claudeBackend,
		"opencode": opencodeBackend,
	}
	code, stdout, stderr := runCLIWithOptions(t, opts, "doctor", "--json")
	if code != ExitSuccess {
		t.Fatalf("doctor --json = %d stderr=%q stdout=%q", code, stderr, stdout)
	}
	if stderr != "" {
		t.Fatalf("doctor wrote unexpected stderr: %q", stderr)
	}
	var report struct {
		Providers []struct {
			Provider    string `json:"provider"`
			Harness     string `json:"harness"`
			ProbeStatus string `json:"probeStatus"`
		} `json:"providers"`
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor output is not JSON: %v\n%s", err, stdout)
	}
	if len(report.Providers) != 8 {
		t.Fatalf("doctor providers = %d, want 8", len(report.Providers))
	}
	for _, p := range report.Providers {
		if p.ProbeStatus != "OK" {
			t.Fatalf("provider %s probe = %q, want OK", p.Provider, p.ProbeStatus)
		}
	}
	code, stdout, _ = runCLIWithOptions(t, opts, "doctor", "--json", "--discovery-only")
	if code != ExitSuccess {
		t.Fatalf("doctor discovery-only = %d stdout=%q", code, stdout)
	}
	if err := json.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("doctor discovery-only output is not JSON: %v\n%s", err, stdout)
	}
	for _, p := range report.Providers {
		if p.ProbeStatus != "SKIPPED" {
			t.Fatalf("provider %s probe = %q, want SKIPPED", p.Provider, p.ProbeStatus)
		}
	}
	code, _, stderr = runCLIWithOptions(t, opts, "doctor", "--provider", "does-not-exist", "--json")
	if code != ExitInvalid || stderr == "" {
		t.Fatalf("doctor unknown provider = %d stderr=%q", code, stderr)
	}
}

func TestNewAppRejectsInvalidBackendForAtConstruction(t *testing.T) {
	var nilOneArg func(provider.ResolvedProvider) (review.Backend, error)
	var nilTwoArg func(provider.ResolvedProvider, string) (review.Backend, error)
	for name, value := range map[string]any{
		"typed nil one argument":  nilOneArg,
		"typed nil two arguments": nilTwoArg,
		"unsupported type":        "not a resolver",
	} {
		t.Run(name, func(t *testing.T) {
			opts := isolatedOptions(t)
			opts.BackendFor = value
			if _, err := NewApp(opts, NewRegistry()); err == nil {
				t.Fatal("NewApp accepted invalid BackendFor")
			} else if review.ErrorClassOf(err) != review.ClassInvalidRequest {
				t.Fatalf("error class = %q, err = %v", review.ErrorClassOf(err), err)
			}
		})
	}
}

func TestRegisterCommandsExplicitCompositionAndCustomCommand(t *testing.T) {
	reg := NewRegistry()
	if err := RegisterCommands(reg); err != nil {
		t.Fatalf("RegisterCommands: %v", err)
	}
	if err := reg.Register(Command{
		Name:    "bridge",
		Summary: "CI bridge test command",
		Usage:   "minao bridge [value]",
		Run: func(ctx context.Context, app *App, args []string) int {
			if len(args) != 1 {
				app.fail(errors.New("bridge requires one argument"))
				return ExitInvalid
			}
			_, _ = app.Stdout().Write([]byte("bridge:" + args[0] + "\n"))
			return ExitSuccess
		},
	}); err != nil {
		t.Fatalf("Register custom command: %v", err)
	}
	if err := reg.Register(Command{Name: "bridge", Run: func(context.Context, *App, []string) int { return 0 }}); err == nil {
		t.Fatal("duplicate command registration should fail")
	}
	opts := isolatedOptions(t)
	var stdout, stderr bytes.Buffer
	opts.Stdout = &stdout
	opts.Stderr = &stderr
	app, err := NewApp(opts, reg)
	if err != nil {
		t.Fatalf("NewApp: %v", err)
	}
	if code := app.Run(context.Background(), []string{"bridge", "ok"}); code != ExitSuccess || stdout.String() != "bridge:ok\n" {
		t.Fatalf("custom command = %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDoctorProfileAuthOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			opts := isolatedOptions(t)
			opts.PathEnv = stageDoctorBinaries(t)
			d := newTestDiscovery(t)
			d.profileAuth[filepath.Join(d.home, ".local", "share", "opencode", "auth.json")+"|opencode-go"] = true
			opts.Discovery = d
			opts.Backends = map[string]review.Backend{"opencode": &testBackend{id: "opencode"}}
			args := []string{"doctor", "--provider", "opencode-go", "--discovery-only", "--json"}
			if enabled {
				args = append(args, "--use-profile-auth")
			}
			_, stdout, stderr := runCLIWithOptions(t, opts, args...)
			var report struct {
				Providers []struct {
					AuthStatus string `json:"authStatus"`
				} `json:"providers"`
			}
			if err := json.Unmarshal([]byte(stdout), &report); err != nil {
				t.Fatalf("invalid report: %v, %s", err, stderr)
			}
			want := "MISSING"
			if enabled {
				want = "FOUND"
			}
			if len(report.Providers) != 1 || report.Providers[0].AuthStatus != want {
				t.Fatalf("expected auth %s", want)
			}
		})
	}
}

func TestReviewProfileAuthOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			opts := isolatedOptions(t, "MINAO_ALLOW_PROFILE_AUTH=true")
			d := newTestDiscovery(t)
			d.profileAuth[filepath.Join(d.home, ".local", "share", "opencode", "auth.json")+"|opencode-go"] = true
			opts.Discovery = d
			b := &testBackend{id: "opencode"}
			opts.Backends = map[string]review.Backend{"opencode": b}
			path := filepath.Join(opts.WorkDir, "sample.go")
			writeCLIFile(t, path, "package sample\n")
			args := []string{"review", path, "--provider", "opencode-go"}
			if enabled {
				args = append(args, "--use-profile-auth")
			}
			code, _, stderr := runCLIWithOptions(t, opts, args...)
			want := ExitUnavailable
			if enabled {
				want = ExitSuccess
			}
			if code != want {
				t.Fatalf("exit %d, want %d: %s", code, want, stderr)
			}
			if !enabled && b.callCount() != 0 {
				t.Fatal("review called backend without credentials")
			}
		})
	}
}
