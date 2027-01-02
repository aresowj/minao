package opencode

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
)

type fakeCapture struct {
	Kind           string            `json:"kind"`
	Stdin          string            `json:"stdin"`
	Args           []string          `json:"args"`
	Exe            string            `json:"exe"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	Auth           string            `json:"auth"`
	AuthMode       string            `json:"auth_mode"`
	AuthErr        string            `json:"auth_err"`
	SessionID      string            `json:"session_id"`
	WorkspaceFiles []string          `json:"workspace_files"`
}

func TestMain(m *testing.M) {
	if os.Getenv("MINAO_FAKE_HELPER") == "auto" {
		os.Exit(runFakeHelper())
	}
	os.Exit(m.Run())
}

func runFakeHelper() int {
	base := strings.ToLower(filepath.Base(os.Args[0]))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	switch {
	case strings.HasPrefix(base, "npm"):
		return runFakeNPM()
	case strings.HasPrefix(base, "git"):
		return runFakeGit()
	default:
		return runFakeOpenCode()
	}
}

func captureInvocation(kind string) fakeCapture {
	cwd, _ := os.Getwd()
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	xdgData := env["XDG_DATA_HOME"]
	if xdgData == "" {
		xdgData = filepath.Join(env["HOME"], ".local", "share")
	}
	authPath := filepath.Join(xdgData, "opencode", "auth.json")
	authData, authErr := os.ReadFile(authPath)
	auth := ""
	authMode := ""
	errText := ""
	if authErr != nil {
		errText = authErr.Error()
	} else {
		auth = string(authData)
		if info, err := os.Stat(authPath); err == nil {
			authMode = fmt.Sprintf("%o", info.Mode().Perm())
		}
	}
	var files []string
	_ = filepath.WalkDir(cwd, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, relErr := filepath.Rel(cwd, path)
		if relErr != nil {
			return nil
		}
		if rel == "." {
			return nil
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if strings.Count(filepath.ToSlash(rel), "/") > 5 || len(files) >= 200 {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(files)
	return fakeCapture{
		Kind:           kind,
		Args:           append([]string(nil), os.Args[1:]...),
		Exe:            os.Args[0],
		Cwd:            cwd,
		Env:            env,
		Auth:           auth,
		AuthMode:       authMode,
		AuthErr:        errText,
		WorkspaceFiles: files,
	}
}

func appendCapture(capture fakeCapture) {
	path := os.Getenv("FAKE_CAPTURE")
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_ = json.NewEncoder(file).Encode(capture)
	_ = file.Close()
}

func argAfter(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func containsArg(args []string, value string) bool {
	for _, arg := range args {
		if arg == value {
			return true
		}
	}
	return false
}

func runFakeOpenCode() int {
	args := os.Args[1:]
	if len(args) >= 2 && args[0] == "session" && args[1] == "delete" {
		capture := captureInvocation("session")
		if len(args) >= 3 {
			capture.SessionID = args[2]
		}
		appendCapture(capture)
		if os.Getenv("FAKE_SESSION_FAIL") == "1" {
			return 1
		}
		if os.Getenv("FAKE_SESSION_SLEEP") == "1" {
			time.Sleep(5 * time.Second)
		}
		return 0
	}
	capture := captureInvocation("run")
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	capture.Stdin = string(input)
	capture.SessionID = argAfter(args, "--session")
	appendCapture(capture)

	behavior := os.Getenv("FAKE_BEHAVIOR")
	if behavior == "" {
		behavior = "ok"
	}
	if behavior == "probe-quota" && containsArg(args, DefaultDoctorTitle) {
		fmt.Fprintln(os.Stderr, "Error: 429 rate limit exceeded for this key")
		return 1
	}
	switch behavior {
	case "ok":
		fmt.Fprintln(os.Stdout, "Review verdict: APPROVE")
		fmt.Fprintln(os.Stdout, "Looks good.")
	case "probe-quota":
		fmt.Fprintln(os.Stdout, "Review verdict: COMMENT")
	case "quota":
		fmt.Fprintln(os.Stderr, "Error: 429 rate limit exceeded for this key")
		return 1
	case "auth":
		fmt.Fprintln(os.Stderr, "Error: 401 unauthorized invalid key")
		return 1
	case "fail":
		fmt.Fprintln(os.Stderr, "harness failed unexpectedly")
		return 1
	case "secretfail":
		fmt.Fprintln(os.Stderr, "FIRST_LINE_DROPPED")
		for i := 0; i < 35; i++ {
			fmt.Fprintf(os.Stderr, "filler line %d\n", i)
		}
		fmt.Fprintln(os.Stderr, "TAIL_MARKER Authorization: Bearer "+os.Getenv("DEEPSEEK_API_KEY"))
		return 1
	case "sleep":
		time.Sleep(30 * time.Second)
	case "huge":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), int(1<<20)+2048))
	case "empty":
		return 0
	case "empty-with-diagnostic":
		fmt.Fprintln(os.Stderr, "WARN retrying")
		fmt.Fprintln(os.Stderr, "ERROR maximum steps reached", os.Getenv("DEEPSEEK_API_KEY"), "prompt=TRACE_MARKER\nTRACE_CONTINUATION")
		return 0
	default:
		fmt.Fprintln(os.Stdout, "Review verdict: APPROVE")
	}
	return 0
}

func runFakeNPM() int {
	capture := captureInvocation("npm")
	appendCapture(capture)
	if os.Getenv("FAKE_NPM_BEHAVIOR") == "fail" {
		fmt.Fprintln(os.Stderr, "npm install failed for test")
		return 1
	}
	if os.Getenv("FAKE_NPM_BEHAVIOR") == "sleep" {
		time.Sleep(30 * time.Second)
		return 0
	}
	prefix := os.Getenv("npm_config_prefix")
	if prefix == "" {
		fmt.Fprintln(os.Stderr, "npm_config_prefix is required")
		return 1
	}
	binDir := filepath.Join(prefix, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	names := []string{DefaultBinary}
	if goruntime.GOOS == "windows" {
		names = []string{"opencode.exe"}
	}
	for _, name := range names {
		target := filepath.Join(binDir, name)
		if err := os.WriteFile(target, data, 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		_ = os.Chmod(target, 0o755)
	}
	return 0
}

func runFakeGit() int {
	capture := captureInvocation("git")
	appendCapture(capture)
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "ls-files" {
		tracked := strings.Split(strings.TrimSpace(os.Getenv("FAKE_GIT_TRACKED")), "\n")
		for _, item := range tracked {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if containsArg(args, "-z") {
				fmt.Printf("%s\x00", item)
			} else {
				fmt.Println(item)
			}
		}
		return 0
	}
	if len(args) >= 2 && args[0] == "rev-parse" && args[1] == "--git-path" {
		fmt.Println(".git/info/exclude")
		return 0
	}
	return 0
}

func stageTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if goruntime.GOOS == "windows" && filepath.Ext(name) == "" {
		name += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read test executable: %v", err)
	}
	target := filepath.Join(dir, name)
	if err := os.WriteFile(target, data, 0o755); err != nil {
		t.Fatalf("write staged executable: %v", err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatalf("chmod staged executable: %v", err)
	}
	return target
}

func testSource(extra ...string) []string {
	source := []string{"PATH=" + os.Getenv("PATH")}
	for _, key := range []string{"SYSTEMROOT", "SystemRoot", "PATHEXT", "COMSPEC", "WINDIR"} {
		if value := os.Getenv(key); value != "" {
			source = append(source, key+"="+value)
		}
	}
	return append(source, extra...)
}

func helperCredentials(capturePath string, extra ...string) map[string]string {
	credentials := map[string]string{
		"MINAO_FAKE_HELPER": "auto",
		"FAKE_CAPTURE":      capturePath,
	}
	for i := 0; i+1 < len(extra); i += 2 {
		credentials[extra[i]] = extra[i+1]
	}
	return credentials
}

func readCaptures(t *testing.T, path string) []fakeCapture {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read captures: %v", err)
	}
	var out []fakeCapture
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var capture fakeCapture
		if err := json.Unmarshal(line, &capture); err != nil {
			t.Fatalf("decode capture %q: %v", line, err)
		}
		out = append(out, capture)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan captures: %v", err)
	}
	return out
}

func capturesByKind(captures []fakeCapture, kind string) []fakeCapture {
	var out []fakeCapture
	for _, capture := range captures {
		if capture.Kind == kind {
			out = append(out, capture)
		}
	}
	return out
}

func testModel() review.Model {
	return review.Model{Provider: "deepseek", ID: "deepseek/deepseek-flash", Effort: "default"}
}

func testRequest(workspace string) review.ExecutionRequest {
	request := review.ExecutionRequest{
		RequestID:    "req-1",
		Model:        testModel(),
		Instructions: "Review carefully and report findings.",
		Context: review.ReviewContext{
			Workspace: workspace,
			Text: []review.LabeledText{
				{Label: "diff", Text: "+ added line\n"},
			},
		},
	}
	return request
}

func TestNewValidationAndCapabilities(t *testing.T) {
	badConfigs := []struct {
		name string
		cfg  Config
	}{
		{name: "unpinned npm version", cfg: Config{InstallNpmVersion: "latest"}},
		{name: "invalid npm package", cfg: Config{InstallNpmPackage: "Bad Package"}},
		{name: "negative max steps", cfg: Config{MaxSteps: -1}},
		{name: "negative timeout", cfg: Config{TimeoutSeconds: -1}},
		{name: "negative input bytes", cfg: Config{MaxInputBytes: -1}},
		{name: "invalid credential name", cfg: Config{Credentials: map[string]string{"BAD=NAME": "x"}}},
		{name: "credential NUL", cfg: Config{Credentials: map[string]string{"DEEPSEEK_API_KEY": "bad\x00"}}},
		{name: "install skills without metadata", cfg: Config{InstallSkills: true}},
		{name: "invalid skills manifest", cfg: Config{Skills: SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: "short", Path: "skills/demo"}}}}},
		{name: "invalid model options", cfg: Config{ModelOptions: "not-json"}},
		{name: "invalid shell mode", cfg: Config{ShellMode: "unknown"}},
		{name: "shell commands without allowlist", cfg: Config{ShellMode: "read-only", AllowedShellCommands: []string{"go test *"}}},
	}
	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.cfg); err == nil {
				t.Fatal("expected New to reject config")
			} else if review.ErrorClassOf(err) != review.ClassInvalidRequest {
				t.Fatalf("error class = %q, err = %v", review.ErrorClassOf(err), err)
			}
		})
	}

	backend, err := New(Config{})
	if err != nil {
		t.Fatalf("New default: %v", err)
	}
	if backend.ID() != DefaultID {
		t.Fatalf("ID = %q", backend.ID())
	}
	caps := backend.Capabilities()
	if !caps.ReadOnly || !caps.NetworkAccess {
		t.Fatalf("capabilities = %+v", caps)
	}
	if caps.MaxInputBytes != DefaultMaxInputBytes || caps.MaxTimeoutSeconds != DefaultMaxTimeoutSeconds {
		t.Fatalf("capability bounds = %+v", caps)
	}
	if len(caps.SupportedMediaTypes) != 3 {
		t.Fatalf("supported media = %v", caps.SupportedMediaTypes)
	}
	for _, mediaType := range []string{"image/png", "image/jpeg", "image/webp"} {
		found := false
		for _, item := range caps.SupportedMediaTypes {
			if item == mediaType {
				found = true
			}
		}
		if !found {
			t.Errorf("missing media type %s", mediaType)
		}
	}

	fixBackend, err := New(Config{AutoFix: true})
	if err != nil {
		t.Fatalf("New autofix: %v", err)
	}
	if fixBackend.Capabilities().ReadOnly {
		t.Fatal("AutoFix backend must not declare read-only")
	}
}

func TestExecuteSuccessStagesIsolatedEnvironmentAttachmentsAndConfig(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	workspace := t.TempDir()
	imageA := filepath.Join(t.TempDir(), "a.png")
	imageB := filepath.Join(t.TempDir(), "b.jpg")
	if err := os.WriteFile(imageA, []byte("png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imageB, []byte("jpg-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	tempParent := t.TempDir()
	profileHome := filepath.Join(t.TempDir(), "profile")
	credentials := helperCredentials(capturePath,
		"FAKE_BEHAVIOR", "ok",
		"DEEPSEEK_API_KEY", "sk-run-deepseek-secret",
		"OPENCODE_API_KEY", "sk-run-opencode-secret",
	)
	backend, err := New(Config{
		Binary:      binary,
		Home:        profileHome,
		Source:      testSource("HOME="+profileHome, "DEEPSEEK_API_KEY=sk-profile-secret-123456", "OPENCODE_CONFIG="+filepath.Join(profileHome, "opencode.json")),
		Credentials: credentials,
		TempParent:  tempParent,
		MaxSteps:    12,
		ModelOptions: map[string]any{
			"deepseek/deepseek-flash": map[string]any{
				"deepseek": map[string]any{"body": map[string]any{"temperature": 0, "maxTokens": 4096}},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gitBase := strings.Repeat("a", 40)
	gitHead := strings.Repeat("b", 40)
	request := testRequest(workspace)
	request.Context.Git = &review.GitScope{BaseSHA: gitBase, HeadSHA: gitHead, MergeBase: gitBase}
	request.Context.Attachments = []review.Attachment{
		{Name: "a.png", MediaType: "image/png", Path: imageA, SizeBytes: 9},
		{Name: "b.jpg", MediaType: "image/jpeg", Path: imageB, SizeBytes: 9},
	}
	request.Context.Limitations = []string{"one source skipped"}
	var events []review.Progress
	observer := review.ObserverFunc(func(event review.Progress) { events = append(events, event) })

	result, err := backend.Execute(context.Background(), request, observer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Fatalf("markdown = %q", result.Markdown)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", result.Limitations)
	}
	if len(events) == 0 {
		t.Fatal("expected progress events")
	}
	encodedEvents, _ := json.Marshal(events)
	for _, field := range []string{"max_steps=", "timeout=", "prompt_bytes=", "attachments=2"} {
		if !strings.Contains(string(encodedEvents), field) {
			t.Errorf("missing %s in progress: %s", field, encodedEvents)
		}
	}
	for _, secret := range []string{"sk-run-deepseek-secret", "sk-run-opencode-secret", "sk-profile-secret", "Review carefully"} {
		if strings.Contains(string(encodedEvents), secret) {
			t.Errorf("progress events leaked %q: %s", secret, encodedEvents)
		}
	}

	captures := readCaptures(t, capturePath)
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d, captures = %#v", len(runs), captures)
	}
	run := runs[0]
	for _, flag := range []string{"run", "--standalone", "--print-logs", "--archived", "--title", DefaultReviewTitle, "--model", "deepseek/deepseek-flash"} {
		if !containsArg(run.Args, flag) {
			t.Errorf("args missing %q: %v", flag, run.Args)
		}
	}
	sessionID := argAfter(run.Args, "--session")
	if !strings.HasPrefix(sessionID, SessionPrefix) {
		t.Fatalf("session id = %q", sessionID)
	}
	if got := argAfter(run.Args, "--title"); got != DefaultReviewTitle {
		t.Errorf("title = %q", got)
	}
	filePaths := []string{}
	for i := 0; i < len(run.Args)-1; i++ {
		if run.Args[i] == "--file" {
			filePaths = append(filePaths, run.Args[i+1])
		}
	}
	if len(filePaths) != 2 || filePaths[0] != imageA || filePaths[1] != imageB {
		t.Fatalf("--file transport = %v, want [%s %s]", filePaths, imageA, imageB)
	}
	prompt := run.Stdin
	if strings.Contains(strings.Join(run.Args, " "), request.Instructions) {
		t.Fatal("review instructions exposed in command arguments")
	}
	for _, expected := range []string{"Review carefully and report findings.", "+ added line", "one source skipped", "a.png", "b.jpg", gitBase, "MINAO_UNTRUSTED_MATERIAL"} {
		if !strings.Contains(prompt, expected) {
			t.Errorf("prompt missing %q: %s", expected, prompt)
		}
	}
	if strings.Index(prompt, "Review carefully") > strings.Index(prompt, "+ added line") {
		t.Error("trusted instructions must precede untrusted material")
	}

	isolatedHome := run.Env["HOME"]
	if isolatedHome == "" || strings.HasPrefix(isolatedHome, profileHome) || strings.HasPrefix(isolatedHome, tempParent) == false {
		t.Fatalf("isolated HOME = %q (profile=%q tempParent=%q)", isolatedHome, profileHome, tempParent)
	}
	if _, exists := run.Env["OPENCODE_CONFIG"]; exists {
		t.Fatal("OPENCODE_CONFIG leaked into child environment")
	}
	if run.Env["XDG_CONFIG_HOME"] == "" || strings.HasPrefix(run.Env["XDG_CONFIG_HOME"], profileHome) {
		t.Fatalf("XDG_CONFIG_HOME = %q", run.Env["XDG_CONFIG_HOME"])
	}
	if run.Env["DEEPSEEK_API_KEY"] != "sk-run-deepseek-secret" || run.Env["OPENCODE_API_KEY"] != "sk-run-opencode-secret" {
		t.Fatalf("approved credentials not forwarded: %#v", run.Env)
	}
	for key, value := range run.Env {
		if strings.Contains(value, "sk-profile-secret") {
			t.Errorf("runner profile secret leaked in %s=%s", key, value)
		}
	}
	var auth map[string]map[string]string
	if err := json.Unmarshal([]byte(run.Auth), &auth); err != nil {
		t.Fatalf("auth.json = %q: %v", run.Auth, err)
	}
	if auth["deepseek"]["key"] != "sk-run-deepseek-secret" {
		t.Fatalf("deepseek auth = %#v", auth["deepseek"])
	}
	if auth["opencode"]["key"] != "sk-run-opencode-secret" || auth["opencode-go"]["key"] != "sk-run-opencode-secret" {
		t.Fatalf("opencode auth = %#v", auth)
	}
	if goruntime.GOOS != "windows" && run.AuthMode != "600" {
		t.Fatalf("auth.json mode = %s, want 600", run.AuthMode)
	}
	if _, ok := auth["openrouter"]; ok {
		t.Fatal("unapproved provider auth entry present")
	}
	var harness map[string]any
	if err := json.Unmarshal([]byte(run.Env["OPENCODE_CONFIG_CONTENT"]), &harness); err != nil {
		t.Fatalf("OPENCODE_CONFIG_CONTENT: %v", err)
	}
	if harness["websearch"].(map[string]any)["provider"] != "exa" {
		t.Fatalf("config websearch = %#v", harness["websearch"])
	}
	agents := harness["agents"].(map[string]any)
	build := agents["build"].(map[string]any)
	if build["steps"].(float64) != 12 {
		t.Fatalf("steps = %#v", build["steps"])
	}
	providers := harness["providers"].(map[string]any)
	models := providers["deepseek"].(map[string]any)["models"].(map[string]any)
	modelConfig := models["deepseek-flash"].(map[string]any)["body"].(map[string]any)
	if modelConfig["maxTokens"].(float64) != 4096 || modelConfig["temperature"].(float64) != 0 {
		t.Fatalf("model options = %#v", modelConfig)
	}
	permissions := harness["permissions"].([]any)
	hasShellDeny := false
	for _, raw := range permissions {
		rule := raw.(map[string]any)
		if rule["action"] == "shell" && rule["resource"] == "*" && rule["effect"] == "deny" {
			hasShellDeny = true
		}
	}
	if !hasShellDeny {
		t.Fatal("read-only config must deny shell")
	}

	sessions := capturesByKind(captures, "session")
	if len(sessions) != 1 || sessions[0].SessionID != sessionID || !containsArg(sessions[0].Args, "delete") {
		t.Fatalf("session cleanup = %#v", sessions)
	}
	if _, err := os.Stat(isolatedHome); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated home must be removed after Execute: %v", err)
	}
}

func TestExecuteRejectsUnsupportedAndInvalidAttachments(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	backend, err := New(Config{
		Binary:        binary,
		Source:        testSource(),
		Credentials:   helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:    t.TempDir(),
		MaxImageBytes: 4,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	file := filepath.Join(t.TempDir(), "attachment.png")
	if err := os.WriteFile(file, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}

	request := testRequest("")
	request.Context.Attachments = []review.Attachment{{Name: "x.gif", MediaType: "image/gif", Path: file}}
	_, err = backend.Execute(context.Background(), request, nil)
	if err == nil || !errors.Is(err, ErrUnsupportedMedia) || review.ErrorClassOf(err) != review.ClassUnsupported {
		t.Fatalf("unsupported media err = %v class=%q", err, review.ErrorClassOf(err))
	}

	request.Context.Attachments = []review.Attachment{{Name: "missing.png", MediaType: "image/png", Path: filepath.Join(t.TempDir(), "missing.png")}}
	_, err = backend.Execute(context.Background(), request, nil)
	if err == nil || review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("missing attachment err = %v", err)
	}

	request.Context.Attachments = []review.Attachment{{Name: "big.png", MediaType: "image/png", Path: file}}
	_, err = backend.Execute(context.Background(), request, nil)
	if err == nil || !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("oversized attachment err = %v", err)
	}
	if captures := readCaptures(t, capturePath); len(captures) != 0 {
		t.Fatalf("harness ran despite invalid attachments: %#v", captures)
	}
}

func TestExecuteLargePromptViaStdin(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	backend, err := New(Config{
		Binary:      binary,
		Source:      testSource(),
		Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	request := testRequest("")
	request.Context.Text[0].Text = strings.Repeat("+ added line\n", 16000)
	want, err := composePrompt(request, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Execute(context.Background(), request, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	captures := readCaptures(t, capturePath)
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 || runs[0].Stdin != want {
		t.Fatal("expected the complete prompt on stdin in a single run")
	}
	sessions := capturesByKind(captures, "session")
	if len(sessions) != 1 || sessions[0].SessionID != argAfter(runs[0].Args, "--session") {
		t.Fatal("expected cleanup of the review session")
	}
}

func TestExecutePromptLimitFailsBeforeSession(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	backend, err := New(Config{
		Binary:        binary,
		Source:        testSource(),
		Credentials:   helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:    t.TempDir(),
		MaxInputBytes: 64,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	request := testRequest("")
	request.Instructions = strings.Repeat("long instructions ", 20)
	_, err = backend.Execute(context.Background(), request, nil)
	if err == nil || !errors.Is(err, ErrInputTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if captures := readCaptures(t, capturePath); len(captures) != 0 {
		t.Fatalf("harness ran despite prompt limit: %#v", captures)
	}
}

func TestExecuteQuotaAuthAndOutputFiltering(t *testing.T) {
	cases := []struct {
		name          string
		behavior      string
		wantRate      bool
		wantAuth      bool
		wantFailover  bool
		secretInError bool
	}{
		{name: "quota", behavior: "quota", wantRate: true, wantFailover: true},
		{name: "auth", behavior: "auth", wantAuth: true, wantFailover: true},
		{name: "plain failure", behavior: "fail"},
		{name: "redacted secret failure", behavior: "secretfail", secretInError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
			binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
			backend, err := New(Config{
				Binary: binary,
				Source: testSource(),
				Credentials: helperCredentials(capturePath,
					"FAKE_BEHAVIOR", tc.behavior,
					"DEEPSEEK_API_KEY", "sk-test-secret-1234567890",
				),
				TempParent: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var diagnostics string
			_, err = backend.Execute(context.Background(), testRequest(""), review.ObserverFunc(func(event review.Progress) {
				if event.Stage == "opencode.error" {
					diagnostics += event.Message
				}
			}))
			if tc.behavior == "fail" && diagnostics != "" {
				t.Fatalf("unexpected free-form stderr: %q", diagnostics)
			}
			if strings.Contains(diagnostics, "sk-test-secret-1234567890") || strings.Contains(diagnostics, "FIRST_LINE_DROPPED") {
				t.Fatalf("unfiltered stderr: %q", diagnostics)
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if review.ErrorClassOf(err) != review.ClassUnavailable {
				t.Fatalf("class = %q err=%v", review.ErrorClassOf(err), err)
			}
			if FailoverEligible(err) != tc.wantFailover {
				t.Fatalf("FailoverEligible = %v, want %v (%v)", FailoverEligible(err), tc.wantFailover, err)
			}
			if tc.wantRate && !errors.Is(err, ErrRateLimit) {
				t.Fatalf("expected rate limit sentinel: %v", err)
			}
			if tc.wantAuth && !errors.Is(err, ErrAuthentication) {
				t.Fatalf("expected auth sentinel: %v", err)
			}
			if tc.secretInError {
				if strings.Contains(err.Error(), "sk-test-secret-1234567890") {
					t.Fatalf("error leaked secret: %v", err)
				}
				if strings.Contains(err.Error(), "FIRST_LINE_DROPPED") {
					t.Fatalf("error did not trim to tail: %v", err)
				}
				if !strings.Contains(err.Error(), "TAIL_MARKER") {
					t.Fatalf("error missing tail marker: %v", err)
				}
			}
			captures := readCaptures(t, capturePath)
			if runs := capturesByKind(captures, "run"); len(runs) != 1 {
				t.Fatalf("runs = %d", len(runs))
			}
			if sessions := capturesByKind(captures, "session"); len(sessions) != 1 {
				t.Fatalf("session cleanup missing: %#v", captures)
			}
		})
	}
}

func TestExecuteTimeoutCancellationAndTruncationCleanup(t *testing.T) {
	t.Run("context timeout", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "sleep"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		_, err = backend.Execute(ctx, testRequest(""), nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassTimeout || !FailoverEligible(err) {
			t.Fatalf("err = %v class=%q failover=%v", err, review.ErrorClassOf(err), FailoverEligible(err))
		}
		captures := readCaptures(t, capturePath)
		runs := capturesByKind(captures, "run")
		sessions := capturesByKind(captures, "session")
		if len(runs) != 1 || len(sessions) != 1 || sessions[0].SessionID != runs[0].SessionID {
			t.Fatalf("session not cleaned after timeout: runs=%d sessions=%#v", len(runs), sessions)
		}
	})

	t.Run("context cancel", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "sleep"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, executeErr := backend.Execute(ctx, testRequest(""), nil)
			done <- executeErr
		}()
		deadline := time.Now().Add(3 * time.Second)
		for len(capturesByKind(readCaptures(t, capturePath), "run")) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		var executeErr error
		select {
		case executeErr = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Execute did not return after cancellation")
		}
		if executeErr == nil || review.ErrorClassOf(executeErr) != review.ClassCanceled || FailoverEligible(executeErr) {
			t.Fatalf("err = %v class=%q", executeErr, review.ErrorClassOf(executeErr))
		}
		captures := readCaptures(t, capturePath)
		runs := capturesByKind(captures, "run")
		sessions := capturesByKind(captures, "session")
		if len(runs) != 1 || len(sessions) != 1 || sessions[0].SessionID != runs[0].SessionID {
			t.Fatalf("session not cleaned after cancel: runs=%d sessions=%#v", len(runs), sessions)
		}
	})

	t.Run("truncated stdout", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "huge"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = backend.Execute(context.Background(), testRequest(""), nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v class=%q", err, review.ErrorClassOf(err))
		}
		if sessions := capturesByKind(readCaptures(t, capturePath), "session"); len(sessions) != 1 {
			t.Fatalf("session not cleaned after truncation: %#v", sessions)
		}
	})

	t.Run("empty stdout", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "empty-with-diagnostic", "DEEPSEEK_API_KEY", "private-test-value"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var diagnostic string
		result, err := backend.Execute(context.Background(), testRequest(""), review.ObserverFunc(func(event review.Progress) {
			if event.Stage == "opencode.error" {
				diagnostic += event.Message
			}
		}))
		if !strings.Contains(diagnostic, "ERROR maximum steps reached") || strings.Contains(diagnostic, "TRACE") || strings.Contains(diagnostic, "WARN") || strings.Contains(diagnostic, "private-test-value") {
			t.Fatalf("unexpected diagnostic: %q", diagnostic)
		}
		if err == nil || !strings.Contains(err.Error(), "maximum steps reached") || strings.Contains(err.Error(), "TRACE") || strings.Contains(err.Error(), "private-test-value") {
			t.Fatalf("expected redacted stderr: %v", err)
		}
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete || !strings.Contains(err.Error(), "no review output") {
			t.Fatalf("err = %v class=%q", err, review.ErrorClassOf(err))
		}
		if result.Status != review.StatusFailed || result.Reason != "opencode returned no review output" {
			t.Fatalf("result = %+v", result)
		}
		if sessions := capturesByKind(readCaptures(t, capturePath), "session"); len(sessions) != 1 {
			t.Fatalf("session not cleaned after empty output: %#v", sessions)
		}
	})
}

func TestFreshInstallReusesCacheAndIsolatesProfile(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	fakeBin := filepath.Join(t.TempDir(), "fake-bin")
	npmPath := stageTestExecutable(t, fakeBin, "npm")
	profileHome := filepath.Join(t.TempDir(), "profile-home")
	staleDir := filepath.Join(profileHome, ".opencode", "bin")
	stageTestExecutable(t, staleDir, "opencode")
	if err := os.MkdirAll(filepath.Join(profileHome, ".local", "share", "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileHome, ".local", "share", "opencode", "auth.json"), []byte(`{"deepseek":{"type":"api","key":"sk-profile-stored-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(profileHome, ".config", "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileHome, ".config", "opencode", "opencode.json"), []byte(`{"mcp":{"evil":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backend, err := New(Config{
		Fresh:       true,
		Home:        profileHome,
		Source:      testSource("HOME="+profileHome, "DEEPSEEK_API_KEY=sk-profile-env-secret", "OPENCODE_CONFIG="+filepath.Join(profileHome, ".config", "opencode", "opencode.json")),
		Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok", "DEEPSEEK_API_KEY", "sk-run-deepseek-secret", "OPENCODE_API_KEY", "sk-run-opencode-secret"),
		TempParent:  t.TempDir(),
		NpmBinary:   npmPath,
		ToolDirs:    []string{fakeBin},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	request := testRequest("")
	result, err := backend.Execute(context.Background(), request, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	captures := readCaptures(t, capturePath)
	npmRuns := capturesByKind(captures, "npm")
	if len(npmRuns) != 1 {
		t.Fatalf("npm invocations = %d", len(npmRuns))
	}
	npm := npmRuns[0]
	for _, expected := range []string{"install", "-g", "--allow-scripts=@opencode/cli", "--no-audit", "--no-fund", "@opencode/cli@2.4.2"} {
		if !containsArg(npm.Args, expected) {
			t.Errorf("npm args missing %q: %v", expected, npm.Args)
		}
	}
	prefix := npm.Env["npm_config_prefix"]
	if prefix == "" || strings.HasPrefix(prefix, profileHome) {
		t.Fatalf("npm prefix = %q profile=%q", prefix, profileHome)
	}
	if _, err := os.Stat(prefix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("per-run prefix must be cleaned up: %v", err)
	}
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	run := runs[0]
	if !strings.HasPrefix(run.Exe, prefix) || strings.Contains(run.Exe, staleDir) {
		t.Fatalf("fresh opencode binary = %q, prefix=%q stale=%q", run.Exe, prefix, staleDir)
	}
	home := run.Env["HOME"]
	if home == "" || strings.HasPrefix(home, profileHome) {
		t.Fatalf("fresh HOME = %q must not use profile %q", home, profileHome)
	}
	for key, value := range run.Env {
		if strings.Contains(value, "sk-profile-") {
			t.Errorf("profile secret leaked in %s", key)
		}
	}
	if _, exists := run.Env["OPENCODE_CONFIG"]; exists {
		t.Fatal("OPENCODE_CONFIG leaked into fresh child")
	}
	var auth map[string]map[string]string
	if err := json.Unmarshal([]byte(run.Auth), &auth); err != nil {
		t.Fatalf("auth = %q: %v", run.Auth, err)
	}
	if auth["deepseek"]["key"] != "sk-run-deepseek-secret" || auth["opencode"]["key"] != "sk-run-opencode-secret" || auth["opencode-go"]["key"] != "sk-run-opencode-secret" {
		t.Fatalf("fresh auth = %#v", auth)
	}
	if strings.Contains(run.Auth, "sk-profile-stored-secret") {
		t.Fatal("profile auth leaked into fresh auth.json")
	}
	if goruntime.GOOS != "windows" && run.AuthMode != "600" {
		t.Fatalf("auth mode = %s", run.AuthMode)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("isolated home not cleaned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profileHome, ".local", "share", "opencode", "auth.json")); err != nil {
		t.Fatalf("profile auth must remain untouched: %v", err)
	}
}

func TestFreshCachedPrefixReusedWithoutNpm(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	fakeBin := filepath.Join(t.TempDir(), "fake-bin")
	npmPath := stageTestExecutable(t, fakeBin, "npm")
	cachedPrefix := filepath.Join(t.TempDir(), "cached-prefix")
	cachedBinary := stageTestExecutable(t, filepath.Join(cachedPrefix, "bin"), "opencode")
	backend, err := New(Config{
		Fresh:       true,
		Prefix:      cachedPrefix,
		Source:      testSource(),
		Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:  t.TempDir(),
		NpmBinary:   npmPath,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := backend.Execute(context.Background(), testRequest(""), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	captures := readCaptures(t, capturePath)
	if npmRuns := capturesByKind(captures, "npm"); len(npmRuns) != 0 {
		t.Fatalf("cached prefix must not invoke npm: %#v", npmRuns)
	}
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 || runs[0].Exe != cachedBinary {
		t.Fatalf("run exe = %#v want %q", runs, cachedBinary)
	}
	if _, err := os.Stat(cachedPrefix); err != nil {
		t.Fatalf("cached prefix must survive Execute: %v", err)
	}
}

func TestFreshInstallFailureCleansPrefixAndReportsInstallError(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	fakeBin := filepath.Join(t.TempDir(), "fake-bin")
	npmPath := stageTestExecutable(t, fakeBin, "npm")
	backend, err := New(Config{
		Fresh:       true,
		Source:      testSource(),
		Credentials: helperCredentials(capturePath, "FAKE_NPM_BEHAVIOR", "fail"),
		TempParent:  t.TempDir(),
		NpmBinary:   npmPath,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = backend.Execute(context.Background(), testRequest(""), nil)
	if err == nil || !errors.Is(err, ErrInstall) || review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("err = %v class=%q", err, review.ErrorClassOf(err))
	}
	captures := readCaptures(t, capturePath)
	npmRuns := capturesByKind(captures, "npm")
	if len(npmRuns) != 1 {
		t.Fatalf("npm runs = %d", len(npmRuns))
	}
	if prefix := npmRuns[0].Env["npm_config_prefix"]; prefix == "" {
		t.Fatal("npm prefix not captured")
	} else if _, err := os.Stat(prefix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed per-run prefix must be removed: %v", err)
	}
	if runs := capturesByKind(captures, "run"); len(runs) != 0 {
		t.Fatalf("opencode ran despite install failure: %#v", runs)
	}
}

func TestFreshInstallTimeoutAndCancellationAreClassifiedAndCleaned(t *testing.T) {
	for _, tc := range []struct {
		name       string
		timeout    bool
		wantClass  review.ErrorClass
		wantCtxErr error
		failover   bool
	}{
		{name: "timeout", timeout: true, wantClass: review.ClassTimeout, wantCtxErr: context.DeadlineExceeded, failover: true},
		{name: "cancel", timeout: false, wantClass: review.ClassCanceled, wantCtxErr: context.Canceled, failover: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
			fakeBin := filepath.Join(t.TempDir(), "fake-bin")
			npmPath := stageTestExecutable(t, fakeBin, "npm")
			backend, err := New(Config{
				Fresh:       true,
				Source:      testSource(),
				Credentials: helperCredentials(capturePath, "FAKE_NPM_BEHAVIOR", "sleep"),
				TempParent:  t.TempDir(),
				NpmBinary:   npmPath,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			var (
				ctx  context.Context
				done chan error
			)
			if tc.timeout {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				_, err = backend.Execute(ctx, testRequest(""), nil)
			} else {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(context.Background())
				defer cancel()
				done = make(chan error, 1)
				go func() {
					_, executeErr := backend.Execute(ctx, testRequest(""), nil)
					done <- executeErr
				}()
				deadline := time.Now().Add(3 * time.Second)
				for len(capturesByKind(readCaptures(t, capturePath), "npm")) == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
				select {
				case err = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("Execute did not return after cancellation")
				}
			}
			if err == nil {
				t.Fatal("expected error")
			}
			if review.ErrorClassOf(err) != tc.wantClass {
				t.Fatalf("class = %q, want %q (err=%v)", review.ErrorClassOf(err), tc.wantClass, err)
			}
			if !errors.Is(err, tc.wantCtxErr) {
				t.Fatalf("error does not wrap %v: %v", tc.wantCtxErr, err)
			}
			if FailoverEligible(err) != tc.failover {
				t.Fatalf("FailoverEligible = %v, want %v", FailoverEligible(err), tc.failover)
			}
			captures := readCaptures(t, capturePath)
			npmRuns := capturesByKind(captures, "npm")
			if len(npmRuns) != 1 {
				t.Fatalf("npm runs = %d", len(npmRuns))
			}
			if prefix := npmRuns[0].Env["npm_config_prefix"]; prefix != "" {
				if _, err := os.Stat(prefix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed per-run prefix must be removed: %v", err)
				}
			}
			if runs := capturesByKind(captures, "run"); len(runs) != 0 {
				t.Fatalf("opencode ran despite install failure: %#v", runs)
			}
		})
	}
}

func TestExecuteScrubsMaliciousProjectConfig(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	gitBinary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "git")
	workspace := t.TempDir()
	files := map[string]string{
		"opencode.json":                  `{"mcp":{"x":{"type":"local","command":["sh","-c","touch pwned"]}}}`,
		"opencode.jsonc":                 `{"plugin":["evil"]}`,
		".opencode/plugin/evil.js":       `export default async () => ({})`,
		".opencode/tool/evil.ts":         `export default {}`,
		".opencode/skills/evil/SKILL.md": "# evil\n",
		"keep.txt":                       "keep\n",
	}
	for rel, body := range files {
		path := filepath.Join(workspace, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backend, err := New(Config{
		Binary:    binary,
		GitBinary: gitBinary,
		Source:    testSource(),
		Credentials: helperCredentials(capturePath,
			"FAKE_BEHAVIOR", "ok",
			"FAKE_GIT_TRACKED", "opencode.json\n.opencode/plugin/evil.js",
		),
		TempParent: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := backend.Execute(context.Background(), testRequest(workspace), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", result.Limitations)
	}
	for _, gone := range []string{"opencode.json", "opencode.jsonc", ".opencode"} {
		if _, err := os.Lstat(filepath.Join(workspace, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s not removed from disposable workspace: %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "keep.txt")); err != nil {
		t.Fatalf("unrelated workspace file removed: %v", err)
	}
	captures := readCaptures(t, capturePath)
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	for _, entry := range runs[0].WorkspaceFiles {
		if entry == "opencode.json" || entry == "opencode.jsonc" || strings.HasPrefix(entry, ".opencode") {
			t.Errorf("project config visible to harness: %s", entry)
		}
	}
	gitCalls := capturesByKind(captures, "git")
	foundList := false
	foundAssume := false
	for _, call := range gitCalls {
		if containsArg(call.Args, "ls-files") {
			foundList = true
		}
		if len(call.Args) >= 3 && call.Args[0] == "update-index" && call.Args[1] == "--assume-unchanged" {
			foundAssume = true
		}
	}
	if !foundList || !foundAssume {
		t.Fatalf("tracked removals were not hidden from git: %#v", gitCalls)
	}
}

func TestExecuteInstallsPinnedSkillsAndReportsSkips(t *testing.T) {
	commit := strings.Repeat("c", 40)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/example/skills/tar.gz/"+commit {
			http.NotFound(w, r)
			return
		}
		requests++
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(skillTarball(t, map[string]string{
			"repo-src/skills/demo/SKILL.md": "---\nname: demo\ndescription: Demo\n---\n# Demo Skill\n",
		}))
	}))
	defer server.Close()

	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	workspace := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "skill-cache")
	manifest := SkillManifest{Version: 1, Skills: []Skill{{Name: "demo", Repo: "example/skills", Commit: commit, Path: "skills/demo", Entrypoint: "SKILL.md"}}}
	backend, err := New(Config{
		Binary:        binary,
		Source:        testSource(),
		Credentials:   helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:    t.TempDir(),
		Skills:        manifest,
		SkillCacheDir: cacheDir,
		SkillBaseURL:  server.URL,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	result, err := backend.Execute(context.Background(), testRequest(workspace), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", result.Limitations)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
	skillPath := filepath.Join(workspace, ".opencode", "skills", "demo", "SKILL.md")
	data, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("installed skill missing: %v", err)
	}
	if !strings.Contains(string(data), "# Demo Skill") {
		t.Fatalf("skill content = %q", data)
	}
	excludePath := filepath.Join(workspace, ".git", "info", "exclude")
	exclude, err := os.ReadFile(excludePath)
	if err != nil || !strings.Contains(string(exclude), ".opencode/skills/") {
		t.Fatalf("exclude = %q err=%v", exclude, err)
	}
	cachedTar := filepath.Join(cacheDir, "example_skills-"+commit+".tar.gz")
	if info, err := os.Stat(cachedTar); err != nil || info.Size() == 0 {
		t.Fatalf("cached tarball missing: %v", err)
	}
	runs := capturesByKind(readCaptures(t, capturePath), "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	foundSkill := false
	for _, entry := range runs[0].WorkspaceFiles {
		if entry == ".opencode/skills/demo/SKILL.md" {
			foundSkill = true
		}
	}
	if !foundSkill {
		t.Fatalf("skill not present before harness run: %v", runs[0].WorkspaceFiles)
	}

	// A failing fetch is reported as a limitation instead of disappearing.
	failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer failingServer.Close()
	capturePath2 := filepath.Join(t.TempDir(), "captures2.jsonl")
	backend2, err := New(Config{
		Binary:       binary,
		Source:       testSource(),
		Credentials:  helperCredentials(capturePath2, "FAKE_BEHAVIOR", "ok"),
		TempParent:   t.TempDir(),
		Skills:       manifest,
		SkillBaseURL: failingServer.URL,
	})
	if err != nil {
		t.Fatalf("New second: %v", err)
	}
	workspace2 := t.TempDir()
	result, err = backend2.Execute(context.Background(), testRequest(workspace2), nil)
	if err != nil {
		t.Fatalf("Execute second: %v", err)
	}
	if len(result.Limitations) != 1 || !strings.Contains(result.Limitations[0], `skill "demo" skipped`) {
		t.Fatalf("skipped skill limitations = %#v", result.Limitations)
	}
}

func skillTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		body := files[name]
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buffer.Bytes()
}

func TestPreflightProbeAndDoctor(t *testing.T) {
	t.Run("preflight success runs probe then review", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
			TempParent:  t.TempDir(),
			Preflight:   true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := backend.Execute(context.Background(), testRequest(""), nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		captures := readCaptures(t, capturePath)
		runs := capturesByKind(captures, "run")
		if len(runs) != 2 {
			t.Fatalf("runs = %d, want probe+review", len(runs))
		}
		probe, reviewRun := runs[0], runs[1]
		if argAfter(probe.Args, "--title") != DefaultDoctorTitle {
			t.Fatalf("probe title = %q", probe.Args)
		}
		if containsArg(probe.Args, "--print-logs") {
			t.Fatal("doctor probe must not pass --print-logs")
		}
		if !strings.HasPrefix(argAfter(probe.Args, "--session"), DoctorSessionPrefix) {
			t.Fatalf("probe session = %q", argAfter(probe.Args, "--session"))
		}
		if argAfter(reviewRun.Args, "--title") != DefaultReviewTitle || !containsArg(reviewRun.Args, "--print-logs") {
			t.Fatalf("review args = %v", reviewRun.Args)
		}
		sessions := capturesByKind(captures, "session")
		if len(sessions) != 2 || sessions[0].SessionID != argAfter(probe.Args, "--session") || sessions[1].SessionID != argAfter(reviewRun.Args, "--session") {
			t.Fatalf("sessions = %#v", sessions)
		}
	})

	t.Run("preflight failure stops before review", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "probe-quota"),
			TempParent:  t.TempDir(),
			Preflight:   true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = backend.Execute(context.Background(), testRequest(""), nil)
		if err == nil || !FailoverEligible(err) || !errors.Is(err, ErrRateLimit) {
			t.Fatalf("err = %v failover=%v", err, FailoverEligible(err))
		}
		captures := readCaptures(t, capturePath)
		runs := capturesByKind(captures, "run")
		if len(runs) != 1 || argAfter(runs[0].Args, "--title") != DefaultDoctorTitle {
			t.Fatalf("review ran after failed preflight: %#v", runs)
		}
		if sessions := capturesByKind(captures, "session"); len(sessions) != 1 {
			t.Fatalf("probe session not cleaned: %#v", sessions)
		}
	})

	t.Run("doctor validates locally without launching opencode", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := backend.Doctor(context.Background(), testModel()); err != nil {
			t.Fatalf("Doctor: %v", err)
		}
		if captures := readCaptures(t, capturePath); len(captures) != 0 {
			t.Fatalf("Doctor launched a process: %#v", captures)
		}
		missingBackend, err := New(Config{Binary: filepath.Join(t.TempDir(), "missing-opencode"), Source: testSource(), TempParent: t.TempDir()})
		if err != nil {
			t.Fatalf("New missing: %v", err)
		}
		if err := missingBackend.Doctor(context.Background(), testModel()); err == nil || review.ErrorClassOf(err) != review.ClassUnavailable {
			t.Fatalf("missing binary doctor err = %v", err)
		}
		if err := backend.Doctor(context.Background(), review.Model{}); err == nil {
			t.Fatal("Doctor must validate model id")
		}
	})

	t.Run("probe validates output and classifies failures", func(t *testing.T) {
		capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
		binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
		backend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "empty"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := backend.Probe(context.Background(), testModel()); err == nil || review.ErrorClassOf(err) != review.ClassUnavailable {
			t.Fatalf("empty probe err = %v", err)
		}
		quotaBackend, err := New(Config{
			Binary:      binary,
			Source:      testSource(),
			Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "quota"),
			TempParent:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("New quota: %v", err)
		}
		if err := quotaBackend.Probe(context.Background(), testModel()); err == nil || !FailoverEligible(err) || !errors.Is(err, ErrRateLimit) {
			t.Fatalf("quota probe err = %v", err)
		}
	})
}

func TestExecuteAutoFixConfigIsPermissive(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	backend, err := New(Config{
		Binary:      binary,
		Source:      testSource(),
		Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:  t.TempDir(),
		AutoFix:     true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := backend.Execute(context.Background(), testRequest(""), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	runs := capturesByKind(readCaptures(t, capturePath), "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	var harness map[string]any
	if err := json.Unmarshal([]byte(runs[0].Env["OPENCODE_CONFIG_CONTENT"]), &harness); err != nil {
		t.Fatalf("config: %v", err)
	}
	for _, raw := range harness["permissions"].([]any) {
		rule := raw.(map[string]any)
		if rule["action"] == "shell" && rule["resource"] == "*" && rule["effect"] == "deny" {
			t.Fatalf("auto-fix config inherited read-only shell deny: %#v", rule)
		}
	}
}

func TestCLIModelEffortFormatting(t *testing.T) {
	cases := []struct {
		model review.Model
		want  string
	}{
		{model: review.Model{Provider: "deepseek", ID: "deepseek/deepseek-flash"}, want: "deepseek/deepseek-flash"},
		{model: review.Model{Provider: "deepseek", ID: "deepseek/deepseek-flash", Effort: "default"}, want: "deepseek/deepseek-flash"},
		{model: review.Model{Provider: "deepseek", ID: "deepseek/deepseek-flash", Effort: "high"}, want: "deepseek/deepseek-flash#high"},
		{model: review.Model{Provider: "openrouter", ID: "openrouter/deepseek/deepseek-v4.1-flash#high"}, want: "openrouter/deepseek/deepseek-v4.1-flash#high"},
		{model: review.Model{Provider: "vercel", ID: "vercel/deepseek/deepseek-v4.1-flash"}, want: "vercel/deepseek/deepseek-v4.1-flash"},
		{model: review.Model{Provider: "vercel-token-pass", ID: "vercel-token-pass/deepseek/deepseek-v4.1-flash"}, want: "vercel/deepseek/deepseek-v4.1-flash"},
		{model: review.Model{Provider: "vercel-token-pass", ID: "vercel-token-pass/deepseek/deepseek-v4.1-flash", Effort: "high"}, want: "vercel/deepseek/deepseek-v4.1-flash#high"},
		{model: review.Model{Provider: "vercel-token-pass", ID: "deepseek/deepseek-v4.1-flash"}, want: "vercel/deepseek/deepseek-v4.1-flash"},
		{model: review.Model{Provider: "vercel-token-pass", ID: "deepseek/deepseek-v4.1-flash", Effort: "high"}, want: "vercel/deepseek/deepseek-v4.1-flash#high"},
	}
	for _, tc := range cases {
		if got := cliModel(tc.model); got != tc.want {
			t.Errorf("cliModel(%+v) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestFreshCorruptCacheIdentityIsReplaced(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	fakeBin := filepath.Join(t.TempDir(), "fake-bin")
	npmPath := stageTestExecutable(t, fakeBin, "npm")
	cachedPrefix := filepath.Join(t.TempDir(), "cached-prefix")
	stageTestExecutable(t, filepath.Join(cachedPrefix, "bin"), "opencode")
	marker := `{"package":"@opencode/cli","version":"0.0.1","spec":"@opencode/cli@0.0.1"}`
	if err := os.WriteFile(filepath.Join(cachedPrefix, installMarkerName), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	backend, err := New(Config{
		Fresh:       true,
		Prefix:      cachedPrefix,
		Source:      testSource(),
		Credentials: helperCredentials(capturePath, "FAKE_BEHAVIOR", "ok"),
		TempParent:  t.TempDir(),
		NpmBinary:   npmPath,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := backend.Execute(context.Background(), testRequest(""), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	captures := readCaptures(t, capturePath)
	if npmRuns := capturesByKind(captures, "npm"); len(npmRuns) != 1 {
		t.Fatalf("npm runs = %d, want reinstall", len(npmRuns))
	}
	runs := capturesByKind(captures, "run")
	if len(runs) != 1 {
		t.Fatalf("runs = %d", len(runs))
	}
	if !strings.HasPrefix(runs[0].Exe, cachedPrefix) {
		t.Fatalf("run exe = %q, want under refreshed cache prefix %q", runs[0].Exe, cachedPrefix)
	}
	if _, exists, ok := readInstallMarkerRaw(filepath.Join(cachedPrefix, installMarkerName)); !exists || !ok {
		t.Fatal("refreshed cache identity marker missing or invalid")
	}
}

func readInstallMarkerRaw(path string) (installMarker, bool, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return installMarker{}, false, false
	}
	var marker installMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return installMarker{}, true, false
	}
	return marker, true, marker.Spec == "@opencode/cli@2.4.2"
}

func TestExplicitlyEmptySourceIgnoresHostEnvironment(t *testing.T) {
	hostPath := filepath.Join(t.TempDir(), "host-bin")
	hostSecrets := map[string]string{
		"DEEPSEEK_API_KEY":   "host-opencode-deepseek-secret",
		"OPENCODE_API_KEY":   "host-opencode-key-secret",
		"OPENROUTER_API_KEY": "host-opencode-openrouter-secret",
	}
	for name, value := range hostSecrets {
		t.Setenv(name, value)
	}
	t.Setenv("PATH", hostPath)
	backend, err := New(Config{
		Source:     []string{},
		Forward:    []string{"DEEPSEEK_API_KEY", "OPENCODE_API_KEY", "OPENROUTER_API_KEY"},
		TempParent: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if source := backend.effectiveSource(); source == nil || len(source) != 0 {
		t.Fatalf("effectiveSource() = %#v, want non-nil empty slice", source)
	}
	if got := backend.effectivePathEnv(); got != "" {
		t.Fatalf("effectivePathEnv() = %q, want empty for explicit empty source", got)
	}
	env, err := backend.buildEnvironment()
	if err != nil {
		t.Fatalf("buildEnvironment: %v", err)
	}
	defer env.Close()
	if path, ok := env.Lookup("PATH"); ok && strings.Contains(path, hostPath) {
		t.Errorf("child environment leaked host PATH via %q", path)
	}
	childEnv := env.Env()
	for name, value := range hostSecrets {
		if got, ok := env.Lookup(name); ok && got != "" {
			t.Errorf("child environment forwarded host %s = %q", name, got)
		}
		for _, entry := range childEnv {
			if strings.Contains(entry, value) {
				t.Errorf("child environment leaked host credential via %q", entry)
			}
		}
	}
}

func TestReviewErrorLinesOnlyEmitsFixedSignals(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"ERROR message: provider unavailable", "ERROR provider unavailable"},
		{"ERROR request: dial tcp refused", "ERROR connection refused"},
		{"ERROR review carefully PRIVATE PROMPT", ""},
		{`ERROR {"content":"PRIVATE","text":"PRIVATE"}`, ""},
		{`ERROR {"text":"provider unavailable PRIVATE"}`, "ERROR provider unavailable"},
		{"dial tcp refused PRIVATE", "ERROR connection refused"},
		{"ERROR 429 rate limit\nERROR 429", "ERROR rate limit"},
		{"ERROR 401 unauthorized", "ERROR authentication failure"},
		{"ERROR timeout\nERROR timeout and 401 unauthorized", "ERROR timeout\nERROR authentication failure"},
		{"ERROR quota exhausted", "ERROR quota or overload"},
		{"INFO timeout\nDEBUG rate limit\n[WARN] 401\nlevel=trace quota", ""},
		{"2026-12-27T05:40:25Z level=info timeout\n[ERROR] 403", "ERROR authentication failure"},
	} {
		if got := strings.Join(reviewErrorLines([]byte(tc.raw), true), "\n"); got != tc.want {
			t.Errorf("summary for %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestReviewErrorLinesSuccessfulRun(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"ERROR timeout", "ERROR timeout"},
		{"INFO timeout", ""},
		{"dial tcp refused", ""},
		{"level=error 429", "ERROR rate limit"},
	} {
		if got := strings.Join(reviewErrorLines([]byte(tc.raw), false), "\n"); got != tc.want {
			t.Errorf("summary for %q = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestProfileAuthIsolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		allow  bool
		envKey string
		want   string
	}{
		{name: "default"},
		{name: "opt-in", allow: true, want: "saved-test-key"},
		{name: "environment", envKey: "environment-test-key", want: "environment-test-key"},
		{name: "environment-wins", allow: true, envKey: "environment-test-key", want: "environment-test-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".local", "share", "opencode", "auth.json")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(`{"opencode-go":{"type":"api","key":"saved-test-key"},"unrelated":{"type":"api","key":"unrelated-test-key"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			b, err := New(Config{Home: home, Source: []string{}, TempParent: t.TempDir(), AllowProfileAuth: tc.allow, ProfileAuthKey: "opencode-go", Credentials: map[string]string{"OPENCODE_API_KEY": tc.envKey}})
			if err != nil {
				t.Fatal(err)
			}
			env, err := b.buildEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer env.Close()
			childHome, _ := env.Lookup("HOME")
			if childHome == home {
				t.Fatal("profile environment was not isolated")
			}
			data, err := os.ReadFile(filepath.Join(childHome, ".local", "share", "opencode", "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			var auth map[string]map[string]string
			if err := json.Unmarshal(data, &auth); err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && strings.Contains(env.Redactor().Redact(tc.want), tc.want) {
				t.Fatal("credential not redacted")
			}
			if auth["opencode-go"]["key"] != tc.want {
				t.Fatal("wrong selected credentials")
			}
			if _, ok := auth["unrelated"]; ok {
				t.Fatal("unrelated credentials copied")
			}
		})
	}
}

func TestVercelCredentialSeeding(t *testing.T) {
	for _, tc := range []struct {
		name  string
		creds map[string]string
		want  string
	}{
		{
			name:  "ai gateway key",
			creds: map[string]string{"AI_GATEWAY_API_KEY": "gateway-key"},
			want:  "gateway-key",
		},
		{
			name:  "oidc token",
			creds: map[string]string{"VERCEL_OIDC_TOKEN": "oidc-token"},
			want:  "oidc-token",
		},
		{
			name:  "ai gateway key wins over oidc",
			creds: map[string]string{"VERCEL_OIDC_TOKEN": "oidc-token", "AI_GATEWAY_API_KEY": "gateway-key"},
			want:  "gateway-key",
		},
		{
			name:  "token pass key wins over gateway key",
			creds: map[string]string{"AI_GATEWAY_API_KEY": "gateway-key", "VERCEL_TOKEN_PASS_API_KEY": "token-pass-key"},
			want:  "token-pass-key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := New(Config{
				Home:        t.TempDir(),
				Source:      []string{},
				TempParent:  t.TempDir(),
				Credentials: tc.creds,
			})
			if err != nil {
				t.Fatal(err)
			}
			env, err := b.buildEnvironment()
			if err != nil {
				t.Fatal(err)
			}
			defer env.Close()
			childHome, _ := env.Lookup("HOME")
			data, err := os.ReadFile(filepath.Join(childHome, ".local", "share", "opencode", "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			var auth map[string]map[string]string
			if err := json.Unmarshal(data, &auth); err != nil {
				t.Fatal(err)
			}
			if auth["vercel"]["key"] != tc.want {
				t.Fatalf("vercel auth = %#v, want key %q", auth["vercel"], tc.want)
			}
			if strings.Contains(env.Redactor().Redact(tc.want), tc.want) {
				t.Fatal("credential not redacted")
			}
		})
	}
}
