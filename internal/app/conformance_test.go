package app

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/backend"
	"github.com/aresowj/minao/internal/backend/backendtest"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestMain(m *testing.M) {
	if code, ok := conformanceStubIfInvoked(); ok {
		os.Exit(code)
	}
	code := m.Run()
	conformanceCleanupStubs()
	os.Exit(code)
}

func TestBuiltinAdapterConformanceContracts(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		backendtest.Run(t, claudeConformanceFactory)
	})
	t.Run("opencode", func(t *testing.T) {
		backendtest.Run(t, opencodeConformanceFactory)
	})
	t.Run("codex", func(t *testing.T) {
		backendtest.Run(t, codexConformanceFactory)
	})
	t.Run("http", func(t *testing.T) {
		backendtest.Run(t, httpConformanceFactory)
	})
}

func conformanceRequest(model review.Model) review.ExecutionRequest {
	return review.ExecutionRequest{
		RequestID:    "req-conformance",
		Model:        model,
		Instructions: "Review the supplied material for correctness and report actionable findings.",
		Context: review.ReviewContext{
			Text: []review.LabeledText{{
				Label: "main.go",
				Text:  "package main\n\nfunc main() {}\n" + backendtest.MaterialMarker,
			}},
		},
	}
}

func conformanceBuild(t *testing.T, rp provider.ResolvedProvider, opts backend.BuildOptions) review.Backend {
	t.Helper()
	catalog, err := NewBackendCatalog()
	if err != nil {
		t.Fatalf("NewBackendCatalog: %v", err)
	}
	built, err := catalog.Build(rp, opts)
	if err != nil {
		t.Fatalf("catalog.Build(%s): %v", rp.HarnessName, err)
	}
	return built
}

func conformanceSourceEnv(extra ...string) []string {
	env := make([]string, 0, 8+len(extra))
	for _, name := range []string{"PATH", "SYSTEMROOT", "SystemRoot", "PATHEXT", "COMSPEC", "WINDIR"} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "LANG=C.UTF-8", "TERM=dumb")
	return append(env, extra...)
}

func conformanceResolved(rp provider.ResolvedProvider) provider.ResolvedProvider {
	rp.Harness.Capabilities.MaxInputBytes = 2048
	rp.Harness.Capabilities.MaxTimeoutSeconds = 30
	if rp.Harness.TimeoutSeconds > 0 {
		rp.Harness.TimeoutSeconds = 30
	}
	return rp
}

func claudeConformanceFactory(t *testing.T, cfg backendtest.Config) backendtest.Fixture {
	t.Helper()
	stub := conformanceStageStub(t, t.TempDir(), "claude", string(cfg.Scenario))
	rp := conformanceResolved(claudeResolved("claude"))
	built := conformanceBuild(t, rp, backend.BuildOptions{
		LookupEnv: func(name string) (string, bool) {
			if name == "ANTHROPIC_API_KEY" {
				return cfg.Secret, true
			}
			return "", false
		},
		SourceEnv:  conformanceSourceEnv(),
		Home:       t.TempDir(),
		PathEnv:    filepath.Dir(stub),
		TempParent: cfg.TempParent,
		Binaries:   map[string]string{"claude": stub},
	})
	return backendtest.Fixture{
		Backend: built,
		Request: conformanceRequest(review.Model{
			Provider: "anthropic",
			ID:       "claude-opus",
			Effort:   "medium",
		}),
	}
}

func opencodeConformanceFactory(t *testing.T, cfg backendtest.Config) backendtest.Fixture {
	t.Helper()
	dir := t.TempDir()
	stub := conformanceStageStub(t, dir, "opencode", string(cfg.Scenario))
	_ = conformanceStageStub(t, dir, "git", "")
	rp := conformanceResolved(opencodeResolved("opencode"))
	built := conformanceBuild(t, rp, backend.BuildOptions{
		LookupEnv: func(name string) (string, bool) {
			if name == "OPENCODE_API_KEY" {
				return cfg.Secret, true
			}
			return "", false
		},
		SourceEnv:  conformanceSourceEnv(),
		Home:       t.TempDir(),
		PathEnv:    dir,
		TempParent: cfg.TempParent,
		Binaries:   map[string]string{"opencode": stub},
	})
	return backendtest.Fixture{
		Backend: built,
		Request: conformanceRequest(review.Model{
			Provider: "deepseek",
			ID:       "deepseek/deepseek-flash",
			Effort:   "default",
		}),
	}
}

func codexConformanceFactory(t *testing.T, cfg backendtest.Config) backendtest.Fixture {
	t.Helper()
	stub := conformanceStageStub(t, t.TempDir(), "codex", string(cfg.Scenario))
	rp := conformanceResolved(codexResolved("codex"))
	built := conformanceBuild(t, rp, backend.BuildOptions{
		LookupEnv:  func(string) (string, bool) { return "", false },
		SourceEnv:  conformanceSourceEnv("CODEX_API_KEY=" + cfg.Secret),
		Home:       t.TempDir(),
		PathEnv:    filepath.Dir(stub),
		TempParent: cfg.TempParent,
		Binaries:   map[string]string{"codex": stub},
	})
	return backendtest.Fixture{
		Backend: built,
		Request: conformanceRequest(review.Model{
			Provider: "openai",
			ID:       "gpt-5-codex",
			Effort:   "high",
		}),
	}
}

const conformanceHTTPKeyEnv = "MINAO_CONFORMANCE_HTTP_KEY"

func httpConformanceFactory(t *testing.T, cfg backendtest.Config) backendtest.Fixture {
	t.Helper()
	t.Setenv(conformanceHTTPKeyEnv, cfg.Secret)
	rp := conformanceResolved(httpResolved("http"))
	rp.Provider.AuthEnvVars = []string{conformanceHTTPKeyEnv}
	rp.Provider.ProbeEnvVar = conformanceHTTPKeyEnv
	built := conformanceBuild(t, rp, backend.BuildOptions{
		LookupEnv: func(name string) (string, bool) {
			if name == conformanceHTTPKeyEnv {
				return cfg.Secret, true
			}
			return "", false
		},
		SourceEnv:  conformanceSourceEnv(),
		Home:       t.TempDir(),
		PathEnv:    "/usr/bin",
		TempParent: cfg.TempParent,
		HTTPClient: &http.Client{Transport: conformanceHTTPTransport(cfg.Scenario, cfg.Secret)},
	})
	return backendtest.Fixture{
		Backend: built,
		Request: conformanceRequest(review.Model{
			Provider: "local-http",
			ID:       "good-model",
		}),
	}
}

type conformanceRoundTrip func(*http.Request) (*http.Response, error)

func (f conformanceRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func conformanceHTTPTransport(scenario backendtest.Scenario, secret string) http.RoundTripper {
	return conformanceRoundTrip(func(request *http.Request) (*http.Response, error) {
		if request.Body != nil {
			_, _ = io.Copy(io.Discard, request.Body)
			_ = request.Body.Close()
		}
		switch scenario {
		case backendtest.ScenarioBlocking:
			<-request.Context().Done()
			return nil, request.Context().Err()
		case backendtest.ScenarioMalformed:
			return conformanceHTTPResponse(http.StatusOK, "not-json"), nil
		case backendtest.ScenarioEmpty:
			return conformanceHTTPResponse(http.StatusOK,
				`{"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`), nil
		case backendtest.ScenarioSecretFailure:
			body := fmt.Sprintf(`{"error":{"message":"invalid credential %s","type":"authentication_error"}}`, secret)
			return conformanceHTTPResponse(http.StatusUnauthorized, body), nil
		default:
			return conformanceHTTPResponse(http.StatusOK,
				`{"choices":[{"index":0,"message":{"role":"assistant","content":"## Summary\nConformance review completed.\nReview verdict: COMMENT"},"finish_reason":"stop"}]}`), nil
		}
	})
}

func conformanceHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

var (
	conformanceStubMu   sync.Mutex
	conformanceStubOnce sync.Once
	conformanceStubDir  string
	conformanceStubPath string
	conformanceStubErr  error
)

func conformanceStubSource(t *testing.T) string {
	t.Helper()
	conformanceStubOnce.Do(func() {
		executable, err := os.Executable()
		if err != nil {
			conformanceStubErr = fmt.Errorf("locate test executable: %w", err)
			return
		}
		data, err := os.ReadFile(executable)
		if err != nil {
			conformanceStubErr = fmt.Errorf("read test executable: %w", err)
			return
		}
		dir, err := os.MkdirTemp("", "minao-app-conformance-")
		if err != nil {
			conformanceStubErr = fmt.Errorf("create stub directory: %w", err)
			return
		}
		path := filepath.Join(dir, "stub")
		if err := os.WriteFile(path, data, 0o755); err != nil {
			_ = os.RemoveAll(dir)
			conformanceStubErr = fmt.Errorf("write stub executable: %w", err)
			return
		}
		conformanceStubDir = dir
		conformanceStubPath = path
	})
	if conformanceStubErr != nil {
		t.Fatalf("conformance stub setup: %v", conformanceStubErr)
	}
	return conformanceStubPath
}

func conformanceCleanupStubs() {
	conformanceStubMu.Lock()
	defer conformanceStubMu.Unlock()
	if conformanceStubDir != "" {
		_ = os.RemoveAll(conformanceStubDir)
		conformanceStubDir = ""
	}
}

func conformanceStageStub(t *testing.T, dir, name, scenario string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create stub directory: %v", err)
	}
	fileName := name
	if goruntime.GOOS == "windows" {
		fileName += ".exe"
	}
	target := filepath.Join(dir, fileName)
	source := conformanceStubSource(t)
	if err := os.Link(source, target); err != nil {
		data, readErr := os.ReadFile(source)
		if readErr != nil {
			t.Fatalf("read shared stub: %v", readErr)
		}
		if writeErr := os.WriteFile(target, data, 0o755); writeErr != nil {
			t.Fatalf("write stub %s: %v", name, writeErr)
		}
	}
	_ = os.Chmod(target, 0o755)
	if scenario != "" {
		if err := os.WriteFile(filepath.Join(dir, "scenario"), []byte(scenario), 0o600); err != nil {
			t.Fatalf("write stub scenario: %v", err)
		}
	}
	return target
}

func conformanceStubIfInvoked() (int, bool) {
	base := filepath.Base(os.Args[0])
	base = strings.TrimSuffix(base, filepath.Ext(base))
	switch strings.ToLower(base) {
	case "claude":
		return conformanceClaudeStub(), true
	case "opencode":
		return conformanceOpencodeStub(), true
	case "codex":
		return conformanceCodexStub(), true
	case "git":
		return 0, true
	default:
		return 0, false
	}
}

func conformanceScenario() backendtest.Scenario {
	exe := os.Args[0]
	if !filepath.IsAbs(exe) {
		if abs, err := filepath.Abs(exe); err == nil {
			exe = abs
		}
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "scenario"))
	if err != nil {
		if resolved, resolveErr := os.Executable(); resolveErr == nil {
			data, err = os.ReadFile(filepath.Join(filepath.Dir(resolved), "scenario"))
		}
	}
	if err != nil {
		return backendtest.ScenarioSuccess
	}
	return backendtest.Scenario(strings.TrimSpace(string(data)))
}

func conformanceClaudeStub() int {
	switch conformanceScenario() {
	case backendtest.ScenarioSuccess:
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"## Summary\nConformance review completed.\nReview verdict: COMMENT"}`)
		return 0
	case backendtest.ScenarioMalformed:
		fmt.Print("{not valid json\n")
		return 0
	case backendtest.ScenarioEmpty:
		fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":""}`)
		return 0
	case backendtest.ScenarioSecretFailure:
		fmt.Fprintln(os.Stderr, "fatal: upstream rejected credential "+os.Getenv("ANTHROPIC_API_KEY"))
		return 1
	case backendtest.ScenarioBlocking:
		time.Sleep(10 * time.Second)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "unknown conformance scenario")
		return 90
	}
}

func conformanceCodexStub() int {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "--version" {
		fmt.Println("codex-cli 0.50.0")
		return 0
	}
	if len(args) >= 2 && args[0] == "exec" && args[1] == "--help" {
		fmt.Println("Usage: codex exec [OPTIONS]")
		for _, flag := range []string{"--json", "--output-last-message <FILE>", "--sandbox <MODE>", "--skip-git-repo-check", "--image <FILE>", "--model <MODEL>", "--config <key=value>", "--cd <DIR>"} {
			fmt.Println(flag)
		}
		return 0
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	scenario := conformanceScenario()
	if scenario == backendtest.ScenarioBlocking {
		time.Sleep(10 * time.Second)
		return 0
	}
	lastMessagePath := ""
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--output-last-message" {
			lastMessagePath = args[i+1]
		}
	}
	switch scenario {
	case backendtest.ScenarioSuccess:
		if lastMessagePath != "" {
			_ = os.WriteFile(lastMessagePath, []byte("## Summary\nConformance review completed.\nReview verdict: COMMENT\n"), 0o600)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"conformance"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Println(`{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"## Summary\nConformance review completed.\nReview verdict: COMMENT"}}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`)
		return 0
	case backendtest.ScenarioMalformed:
		fmt.Println("not-json")
		return 0
	case backendtest.ScenarioEmpty:
		if lastMessagePath != "" {
			_ = os.WriteFile(lastMessagePath, nil, 0o600)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"conformance"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`)
		return 0
	case backendtest.ScenarioSecretFailure:
		fmt.Printf("{\"type\":\"turn.failed\",\"error\":{\"message\":\"upstream rejected credential %s\"}}\n", os.Getenv("CODEX_API_KEY"))
		return 0
	default:
		fmt.Fprintln(os.Stderr, "unknown conformance scenario")
		return 90
	}
}

func conformanceOpencodeStub() int {
	args := os.Args[1:]
	if len(args) >= 2 && args[0] == "session" && args[1] == "delete" {
		return 0
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	switch conformanceScenario() {
	case backendtest.ScenarioSuccess:
		fmt.Println("## Summary")
		fmt.Println("Conformance review completed.")
		fmt.Println("Review verdict: COMMENT")
		return 0
	case backendtest.ScenarioMalformed:
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), int(1<<20)+4096))
		return 0
	case backendtest.ScenarioEmpty:
		return 0
	case backendtest.ScenarioSecretFailure:
		fmt.Fprintln(os.Stderr, "Error: 401 unauthorized invalid key "+os.Getenv("OPENCODE_API_KEY"))
		return 1
	case backendtest.ScenarioBlocking:
		time.Sleep(10 * time.Second)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "unknown conformance scenario")
		return 90
	}
}
