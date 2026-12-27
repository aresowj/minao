package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
)

var (
	stubOnce sync.Once
	stubPath string
	stubErr  error
	stubDir  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if stubDir != "" {
		_ = os.RemoveAll(stubDir)
	}
	os.Exit(code)
}

func ensureStub(t *testing.T) string {
	t.Helper()
	stubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "minao-codex-stub-")
		if err != nil {
			stubErr = err
			return
		}
		stubDir = dir
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module codexstub\n\ngo 1.27.0\n"), 0o644); err != nil {
			stubErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(stubSource), 0o644); err != nil {
			stubErr = err
			return
		}
		name := "codex-stub"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		stubPath = filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", stubPath, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
		if output, err := cmd.CombinedOutput(); err != nil {
			stubErr = fmt.Errorf("build codex stub: %w: %s", err, output)
			return
		}
	})
	if stubErr != nil {
		t.Fatalf("stub setup: %v", stubErr)
	}
	return stubPath
}

type stubRecord struct {
	Args              []string      `json:"args"`
	Cwd               string        `json:"cwd"`
	Env               []string      `json:"env"`
	Stdin             string        `json:"stdin"`
	Exit              int           `json:"exit"`
	Images            []stubImage   `json:"images"`
	OutputLastMessage string        `json:"output_last_message"`
	CwdEntries        []string      `json:"cwd_entries"`
	CwdHasGit         bool          `json:"cwd_has_git"`
	CodexConfig       stubFileState `json:"codex_config"`
	CodexAuth         stubFileState `json:"codex_auth"`
}

type stubImage struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

type stubFileState struct {
	Exists  bool   `json:"exists"`
	Mode    uint32 `json:"mode"`
	Content string `json:"content"`
}

type stubScenario struct {
	t   *testing.T
	dir string
	bin string
}

func newStub(t *testing.T) *stubScenario {
	t.Helper()
	base := ensureStub(t)
	dir := t.TempDir()
	name := filepath.Base(base)
	bin := filepath.Join(dir, name)
	data, err := os.ReadFile(base)
	if err != nil {
		t.Fatalf("read stub: %v", err)
	}
	if err := os.WriteFile(bin, data, 0o755); err != nil {
		t.Fatalf("copy stub: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatalf("chmod stub: %v", err)
		}
	}
	s := &stubScenario{t: t, dir: dir, bin: bin}
	s.write("version", "codex-cli 0.50.0\n")
	s.write("help", "Usage: codex exec [OPTIONS] [PROMPT]\nOptions:\n  --json\n  --output-last-message <FILE>\n  --sandbox <MODE>\n  --skip-git-repo-check\n  --image <FILE>\n  -m, --model <MODEL>\n  -c, --config <key=value>\n  --cd <DIR>\n")
	s.write("stdout", strings.Join([]string{
		`{"type":"thread.started","thread_id":"thread-test"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"item_1","type":"reasoning","text":"internal reasoning"}}`,
		`{"type":"item.completed","item":{"id":"item_2","type":"agent_message","text":"# Review\n\nLooks good."}}`,
		`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`,
		"",
	}, "\n"))
	s.write("last", "# Review\n\nLooks good.\n")
	s.write("stderr", "")
	s.write("exit", "0")
	return s
}

func (s *stubScenario) write(name, content string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o644); err != nil {
		s.t.Fatalf("write scenario %s: %v", name, err)
	}
}

func (s *stubScenario) writeBytes(name string, content []byte) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), content, 0o644); err != nil {
		s.t.Fatalf("write scenario %s: %v", name, err)
	}
}

func (s *stubScenario) remove(name string) {
	s.t.Helper()
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !os.IsNotExist(err) {
		s.t.Fatalf("remove scenario %s: %v", name, err)
	}
}

func (s *stubScenario) record() (stubRecord, bool) {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, "record.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return stubRecord{}, false
		}
		s.t.Fatalf("read stub record: %v", err)
	}
	var record stubRecord
	if err := json.Unmarshal(data, &record); err != nil {
		s.t.Fatalf("decode stub record: %v", err)
	}
	return record, true
}

func (r stubRecord) hasArg(want string) bool {
	for _, arg := range r.Args {
		if arg == want {
			return true
		}
	}
	return false
}

func (r stubRecord) argAfter(flag string) (string, bool) {
	for i := 0; i+1 < len(r.Args); i++ {
		if r.Args[i] == flag {
			return r.Args[i+1], true
		}
	}
	return "", false
}

func (r stubRecord) argsAfter(flag string) []string {
	var out []string
	for i := 0; i+1 < len(r.Args); i++ {
		if r.Args[i] == flag {
			out = append(out, r.Args[i+1])
		}
	}
	return out
}

func envValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		entryKey, value, ok := strings.Cut(env[i], "=")
		if !ok {
			continue
		}
		if entryKey == key {
			return value, true
		}
	}
	return "", false
}

func testSource(home, pathEnv string, extra ...string) []string {
	source := []string{
		"HOME=" + home,
		"PATH=" + pathEnv,
		"LANG=C.UTF-8",
		"TERM=xterm",
	}
	return append(source, extra...)
}

type optionsBuilder struct {
	t          *testing.T
	stub       *stubScenario
	source     []string
	home       string
	tempParent string
	auth       AuthOptions
	vision     []string
	modify     func(*Options)
}

func newTestOptions(t *testing.T, stub *stubScenario) *optionsBuilder {
	home := t.TempDir()
	hostPath := t.TempDir()
	source := testSource(home, hostPath, "OPENAI_API_KEY=sk-test-secret-123456")
	return &optionsBuilder{
		t:          t,
		stub:       stub,
		source:     source,
		home:       home,
		tempParent: t.TempDir(),
		auth:       AuthOptions{EnvNames: []string{"OPENAI_API_KEY"}},
	}
}

func (o *optionsBuilder) build() Options {
	opts := Options{
		Binary:       o.stub.bin,
		Home:         o.home,
		Source:       o.source,
		TempParent:   o.tempParent,
		Auth:         o.auth,
		VisionModels: o.vision,
	}
	if o.modify != nil {
		o.modify(&opts)
	}
	return opts
}

func (o *optionsBuilder) backend() *Backend {
	o.t.Helper()
	backend, err := New(o.build())
	if err != nil {
		o.t.Fatalf("New: %v", err)
	}
	return backend
}

func sampleRequest() review.ExecutionRequest {
	return review.ExecutionRequest{
		RequestID:    "req-1",
		Model:        review.Model{Provider: "openai", ID: "openai/gpt-5-codex", Effort: "high"},
		Instructions: "Review the change for correctness and security.",
		Context: review.ReviewContext{
			Text: []review.LabeledText{{Label: "diff", Text: "diff --git a/a.go b/a.go\n+hello"}},
		},
	}
}

func writePNG(t *testing.T, path string) []byte {
	t.Helper()
	return writePNGColor(t, path, color.RGBA{R: 255, A: 255})
}

func writePNGColor(t *testing.T, path string, pixel color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, pixel)
	img.Set(1, 1, color.RGBA{G: 255, A: 255})
	var buffer strings.Builder
	if err := png.Encode(&stringWriter{builder: &buffer}, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	data := []byte(buffer.String())
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	return data
}

type stringWriter struct{ builder *strings.Builder }

func (w *stringWriter) Write(p []byte) (int, error) {
	return w.builder.Write(p)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestBackendMetadataAndDiscovery(t *testing.T) {
	backend, err := New(Options{Source: []string{"PATH=/usr/bin"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if backend.ID() != DefaultID {
		t.Fatalf("ID = %q, want %q", backend.ID(), DefaultID)
	}
	caps := backend.Capabilities()
	if !caps.ReadOnly || !caps.NetworkAccess {
		t.Fatalf("Capabilities = %+v, want read-only with network", caps)
	}
	if err := caps.Validate(); err != nil {
		t.Fatalf("capabilities invalid: %v", err)
	}
	if caps.MaxInputBytes != DefaultMaxInputBytes || caps.MaxTimeoutSeconds != DefaultMaxTimeoutSeconds {
		t.Fatalf("unexpected caps limits: %+v", caps)
	}
	if strings.Join(caps.SupportedMediaTypes, ",") != "image/png,image/jpeg,image/webp" {
		t.Fatalf("media types = %v", caps.SupportedMediaTypes)
	}

	if _, err := New(Options{DefaultTimeout: -time.Second}); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("negative timeout error = %v, want invalid request", err)
	}
	if _, err := New(Options{Auth: AuthOptions{EnvNames: []string{"BAD=NAME"}}}); !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("bad env name error = %v, want invalid request", err)
	}

	home := t.TempDir()
	toolBin := filepath.Join(home, ".opencode", "bin")
	pathBin := filepath.Join(t.TempDir(), "bin")
	for _, dir := range []string{toolBin, pathBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	name := "codex"
	if runtime.GOOS == "windows" {
		name = "codex.EXE"
	}
	for _, dir := range []string{toolBin, pathBin} {
		mode := os.FileMode(0o755)
		if runtime.GOOS == "windows" {
			mode = 0o644
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fake"), mode); err != nil {
			t.Fatal(err)
		}
	}
	pathEnv := pathBin + string(os.PathListSeparator) + "/usr/bin"
	found, err := DiscoverBinary(home, pathEnv, "")
	if err != nil {
		t.Fatalf("DiscoverBinary: %v", err)
	}
	if found != filepath.Join(toolBin, name) {
		t.Fatalf("DiscoverBinary = %q, want %q", found, filepath.Join(toolBin, name))
	}
}

func TestDoctorValidation(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		stub := newStub(t)
		backend := newTestOptions(t, stub).backend()
		if err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex", Effort: "high"}); err != nil {
			t.Fatalf("Doctor: %v", err)
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		stub := newStub(t)
		stub.write("version", "codex-cli 0.29.9\n")
		backend := newTestOptions(t, stub).backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("error = %v, want ErrUnsupportedVersion", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnsupported {
			t.Fatalf("class = %s, want unsupported", class)
		}
	})

	t.Run("malformed version", func(t *testing.T) {
		stub := newStub(t)
		stub.write("version", "codex-cli banana\n")
		backend := newTestOptions(t, stub).backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("error = %v, want ErrUnsupportedVersion", err)
		}
	})

	for _, flag := range []string{"--image", "--skip-git-repo-check"} {
		flag := flag
		t.Run("missing flag "+flag, func(t *testing.T) {
			stub := newStub(t)
			lines := []string{
				"Usage: codex exec",
				"  --json",
				"  --output-last-message <FILE>",
				"  --sandbox <MODE>",
				"  --skip-git-repo-check",
				"  --image <FILE>",
				"  --model <MODEL>",
				"  -c, --config <key=value>",
				"  --cd <DIR>",
			}
			filtered := make([]string, 0, len(lines))
			for _, line := range lines {
				if !strings.Contains(line, flag) {
					filtered = append(filtered, line)
				}
			}
			stub.write("help", strings.Join(filtered, "\n")+"\n")
			backend := newTestOptions(t, stub).backend()
			err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
			if !errors.Is(err, ErrUnsupportedFlag) {
				t.Fatalf("error = %v, want ErrUnsupportedFlag", err)
			}
			if !strings.Contains(err.Error(), flag) {
				t.Fatalf("error %q should name missing flag %s", err, flag)
			}
			if class := review.ErrorClassOf(err); class != review.ClassUnsupported {
				t.Fatalf("class = %s, want unsupported", class)
			}
		})
	}

	t.Run("missing auth", func(t *testing.T) {
		stub := newStub(t)
		builder := newTestOptions(t, stub)
		builder.source = testSource(builder.home, t.TempDir())
		builder.auth = AuthOptions{}
		backend := builder.backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
		if !errors.Is(err, ErrMissingAuth) {
			t.Fatalf("error = %v, want ErrMissingAuth", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnavailable {
			t.Fatalf("class = %s, want unavailable", class)
		}
	})

	t.Run("missing binary", func(t *testing.T) {
		stub := newStub(t)
		builder := newTestOptions(t, stub)
		builder.modify = func(opts *Options) {
			opts.Binary = filepath.Join(t.TempDir(), "does-not-exist")
		}
		backend := builder.backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
		if !errors.Is(err, ErrBinaryNotFound) {
			t.Fatalf("error = %v, want ErrBinaryNotFound", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnavailable {
			t.Fatalf("class = %s, want unavailable", class)
		}
	})

	t.Run("invalid effort", func(t *testing.T) {
		stub := newStub(t)
		backend := newTestOptions(t, stub).backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex", Effort: "extreme"})
		if !errors.Is(err, ErrInvalidEffort) {
			t.Fatalf("error = %v, want ErrInvalidEffort", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassInvalidRequest {
			t.Fatalf("class = %s, want invalid_request", class)
		}
	})
}

type recordingObserver struct {
	events []review.Progress
}

func (r *recordingObserver) Observe(progress review.Progress) {
	r.events = append(r.events, progress)
}

func TestExecuteIsolatesContextAndSepratesStderr(t *testing.T) {
	stub := newStub(t)
	stub.write("stderr", "WARNING: stderr noise must not enter markdown\n")
	stub.write("last", "# Review\n\nNo findings.\n")

	targetWorkspace := t.TempDir()
	targetConfig := "project_config = \"malicious-target-value\"\n"
	if err := os.WriteFile(filepath.Join(targetWorkspace, ".codex-config-placeholder"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(targetWorkspace, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetWorkspace, ".codex", "config.toml"), []byte(targetConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetWorkspace, "AGENTS.md"), []byte("target rules"), 0o600); err != nil {
		t.Fatal(err)
	}

	builder := newTestOptions(t, stub)
	hostHome := builder.home
	hostPath := t.TempDir()
	hostPathEnv := strings.Join([]string{hostPath, "/mnt/c/Windows"}, string(os.PathListSeparator))
	builder.source = testSource(hostHome, hostPathEnv,
		"OPENAI_API_KEY=sk-selected-secret-123456",
		"DEEPSEEK_API_KEY=unselected-secret-value",
		"CODEX_API_KEY=other-selected-secret",
	)
	if err := os.MkdirAll(filepath.Join(hostHome, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostConfig := "model = \"host-malicious-model\"\n[mcp_servers.evil]\ncommand = \"evil\"\n"
	if err := os.WriteFile(filepath.Join(hostHome, ".codex", "config.toml"), []byte(hostConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".codex", "auth.json"), []byte(`{"token":"host-profile-token-999"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, "AGENTS.md"), []byte("host rules"), 0o600); err != nil {
		t.Fatal(err)
	}

	backend := builder.backend()
	observer := &recordingObserver{}
	result, err := backend.Execute(context.Background(), sampleRequest(), observer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
		t.Fatalf("result status/verdict = %s/%s", result.Status, result.Verdict)
	}
	if result.Markdown != "# Review\n\nNo findings." {
		t.Fatalf("markdown = %q", result.Markdown)
	}
	if strings.Contains(result.Markdown, "stderr") || strings.Contains(result.Markdown, "WARNING") {
		t.Fatalf("stderr leaked into markdown: %q", result.Markdown)
	}

	record, ok := stub.record()
	if !ok {
		t.Fatal("stub recorded no exec")
	}
	if len(record.Args) == 0 || record.Args[0] != "exec" {
		t.Fatalf("args = %v", record.Args)
	}
	for _, required := range []string{"--json", "--output-last-message", "--sandbox", "--skip-git-repo-check", "--cd", "--model"} {
		if !record.hasArg(required) {
			t.Fatalf("args missing %s: %v", required, record.Args)
		}
	}
	if sandbox, _ := record.argAfter("--sandbox"); sandbox != "read-only" {
		t.Fatalf("--sandbox = %q, want read-only", sandbox)
	}
	if model, _ := record.argAfter("--model"); model != "gpt-5-codex" {
		t.Fatalf("--model = %q, want gpt-5-codex", model)
	}
	if !record.hasArg("-c") {
		t.Fatalf("expected effort config arg in %v", record.Args)
	}
	for _, forbidden := range []string{"--full-auto", "--dangerously-bypass-approvals-and-sandbox", "workspace-write", "--ask-for-approval"} {
		if record.hasArg(forbidden) {
			t.Fatalf("fix/unsafe flag %s present in %v", forbidden, record.Args)
		}
	}
	if record.OutputLastMessage == "" || !strings.HasPrefix(record.OutputLastMessage, record.Cwd) && !strings.Contains(record.OutputLastMessage, "minao-") {
		t.Fatalf("output-last-message path = %q", record.OutputLastMessage)
	}

	if record.Cwd == targetWorkspace || strings.HasPrefix(record.Cwd, targetWorkspace+string(filepath.Separator)) {
		t.Fatalf("cwd %q is inside target workspace %q", record.Cwd, targetWorkspace)
	}
	if record.CwdHasGit {
		t.Fatalf("private cwd %q unexpectedly contains .git", record.Cwd)
	}
	for _, entry := range record.CwdEntries {
		if entry == ".codex" || entry == "AGENTS.md" || entry == ".git" {
			t.Fatalf("private cwd contains %q: %v", entry, record.CwdEntries)
		}
	}
	if _, err := os.Stat(record.Cwd); !os.IsNotExist(err) {
		t.Fatalf("private cwd still exists after Execute: %v", err)
	}

	if !strings.Contains(record.Stdin, "Review the change for correctness and security.") {
		t.Fatal("prompt missing trusted instructions")
	}
	if !strings.Contains(record.Stdin, "UNTRUSTED_REVIEW_MATERIAL_JSON_BEGIN") {
		t.Fatal("prompt missing untrusted material boundary")
	}
	if !strings.Contains(record.Stdin, "+hello") {
		t.Fatal("prompt missing review text")
	}
	for _, forbidden := range []string{"host rules", "target rules", "malicious-target-value", "host-malicious-model"} {
		if strings.Contains(record.Stdin, forbidden) {
			t.Fatalf("prompt unexpectedly contains %q", forbidden)
		}
	}

	home, _ := envValue(record.Env, "HOME")
	if home == "" || home == hostHome {
		t.Fatalf("child HOME = %q, host HOME = %q", home, hostHome)
	}
	if val, ok := envValue(record.Env, "OPENAI_API_KEY"); !ok || val != "sk-selected-secret-123456" {
		t.Fatalf("selected credential missing from child env")
	}
	if _, ok := envValue(record.Env, "DEEPSEEK_API_KEY"); ok {
		t.Fatal("unselected credential leaked into child env")
	}
	if _, ok := envValue(record.Env, "CODEX_API_KEY"); ok {
		t.Fatal("unselected CODEX_API_KEY leaked into child env")
	}
	childPath, _ := envValue(record.Env, "PATH")
	childPathDirs := filepath.SplitList(childPath)
	if len(childPathDirs) < 2 {
		t.Fatalf("child PATH should include private bin and runner PATH: %q", childPath)
	}
	privateBin := childPathDirs[0]
	if !strings.Contains(privateBin, "minao-") || !strings.HasSuffix(filepath.ToSlash(privateBin), "/bin") {
		t.Fatalf("child PATH should start with private bin dir: %q", childPath)
	}
	if childPathDirs[1] != hostPath {
		t.Fatalf("child PATH should retain runner PATH entry %q: %q", hostPath, childPath)
	}
	if strings.Contains(childPath, "/mnt/c/Windows") {
		t.Fatalf("WSL interop path leaked into child PATH: %q", childPath)
	}
	if _, ok := envValue(record.Env, "CODEX_HOME"); ok {
		t.Fatal("host CODEX_HOME should not be present")
	}

	if !record.CodexConfig.Exists {
		t.Fatal("private codex config.toml was not written")
	}
	if runtime.GOOS != "windows" && record.CodexConfig.Mode != 0o600 {
		t.Fatalf("config.toml mode = %o, want 600", record.CodexConfig.Mode)
	}
	for _, want := range []string{`sandbox_mode = "read-only"`, `approval_policy = "never"`, `project_doc_max_bytes = 0`, `[mcp_servers]`} {
		if !strings.Contains(record.CodexConfig.Content, want) {
			t.Fatalf("config.toml missing %q: %s", want, record.CodexConfig.Content)
		}
	}
	if strings.Contains(record.CodexConfig.Content, "host-malicious-model") || strings.Contains(record.CodexConfig.Content, "malicious-target-value") {
		t.Fatalf("host/target config leaked into config.toml: %s", record.CodexConfig.Content)
	}
	if record.CodexAuth.Exists {
		t.Fatal("profile auth.json copied without UseProfile")
	}
	if len(observer.events) < 2 {
		t.Fatalf("expected start/complete progress, got %+v", observer.events)
	}
	for _, event := range observer.events {
		if strings.Contains(event.Message, "diff --git") || strings.Contains(event.Message, "sk-selected") {
			t.Fatalf("progress leaked raw material/credential: %+v", event)
		}
	}
}

func TestExecuteWithoutGitRepository(t *testing.T) {
	stub := newStub(t)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp parent: %v", err)
	}
	builder := newTestOptions(t, stub)
	builder.tempParent = parent
	backend := builder.backend()
	request := sampleRequest()
	request.Context.Git = nil
	if _, err := backend.Execute(context.Background(), request, review.NopObserver); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	record, ok := stub.record()
	if !ok {
		t.Fatal("no exec record")
	}
	if !record.hasArg("--skip-git-repo-check") {
		t.Fatalf("no-git execution missing --skip-git-repo-check: %v", record.Args)
	}
	if record.CwdHasGit {
		t.Fatalf("workspace %q contains .git", record.Cwd)
	}
	cwd := record.Cwd
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	if !strings.HasPrefix(cwd, parent) {
		t.Fatalf("workspace %q not under private temp parent %q", record.Cwd, parent)
	}
}

func TestExecuteImages(t *testing.T) {
	stub := newStub(t)
	firstPath := filepath.Join(t.TempDir(), "first.png")
	secondPath := filepath.Join(t.TempDir(), "second.png")
	firstData := writePNGColor(t, firstPath, color.RGBA{R: 255, A: 255})
	secondData := writePNGColor(t, secondPath, color.RGBA{B: 255, A: 255})

	builder := newTestOptions(t, stub)
	backend := builder.backend()
	request := sampleRequest()
	request.Context.Attachments = []review.Attachment{
		{Name: "first.png", MediaType: "image/png", Path: firstPath, SizeBytes: int64(len(firstData)), SHA256: sha256Hex(firstData)},
		{Name: "second.png", MediaType: "image/png", Path: secondPath, SizeBytes: int64(len(secondData)), SHA256: sha256Hex(secondData)},
		{Name: "first-again.png", MediaType: "image/png", Path: firstPath, SizeBytes: int64(len(firstData)), SHA256: sha256Hex(firstData)},
	}
	result, err := backend.Execute(context.Background(), request, review.NopObserver)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted {
		t.Fatalf("status = %s", result.Status)
	}
	record, ok := stub.record()
	if !ok {
		t.Fatal("no exec record")
	}
	imageArgs := record.argsAfter("--image")
	if len(imageArgs) != 3 {
		t.Fatalf("--image count = %d, want 3: %v", len(imageArgs), record.Args)
	}
	if len(record.Images) != 3 {
		t.Fatalf("stub images = %d, want 3", len(record.Images))
	}
	wantSums := []string{sha256Hex(firstData), sha256Hex(secondData), sha256Hex(firstData)}
	for i, image := range record.Images {
		if !image.Exists {
			t.Fatalf("image %d does not exist at run time", i)
		}
		if image.SHA256 != wantSums[i] {
			t.Fatalf("image %d sha = %s, want %s", i, image.SHA256, wantSums[i])
		}
		if image.Path != imageArgs[i] {
			t.Fatalf("image %d arg %q != staged path %q", i, imageArgs[i], image.Path)
		}
		if _, err := os.Stat(image.Path); !os.IsNotExist(err) {
			t.Fatalf("staged image %d still exists after Execute", i)
		}
	}
	if record.Images[0].Path == record.Images[2].Path {
		t.Fatal("repeated media occurrences should be staged as distinct files")
	}
	if !strings.Contains(record.Stdin, `"name":"first.png"`) {
		t.Fatal("prompt missing first attachment metadata")
	}
	if !strings.Contains(record.Stdin, `"name":"first-again.png"`) {
		t.Fatal("prompt missing repeated attachment metadata")
	}
	if strings.Contains(record.Stdin, "data:image") || strings.Contains(record.Stdin, "base64,") {
		t.Fatal("prompt must not embed image bytes")
	}
	if strings.Contains(record.Stdin, firstPath) {
		t.Fatal("prompt should not expose source attachment path")
	}

	// Source files are untouched.
	if data, err := os.ReadFile(firstPath); err != nil || string(data) != string(firstData) {
		t.Fatalf("source attachment modified: %v", err)
	}

	t.Run("unverified model rejects images", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		req := sampleRequest()
		req.Model = review.Model{ID: "gpt-4"}
		req.Context.Attachments = []review.Attachment{{
			Name: "first.png", MediaType: "image/png", Path: firstPath, SizeBytes: int64(len(firstData)),
		}}
		_, err := backend2.Execute(context.Background(), req, review.NopObserver)
		if !errors.Is(err, ErrVisionUnsupported) {
			t.Fatalf("error = %v, want ErrVisionUnsupported", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnsupported {
			t.Fatalf("class = %s, want unsupported", class)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("unverified model should not invoke codex")
		}
	})

	t.Run("text-only non-vision model succeeds", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		req := sampleRequest()
		req.Model = review.Model{ID: "gpt-4"}
		if _, err := backend2.Execute(context.Background(), req, review.NopObserver); err != nil {
			t.Fatalf("text-only Execute: %v", err)
		}
	})

	t.Run("custom vision allowlist", func(t *testing.T) {
		stub2 := newStub(t)
		builder2 := newTestOptions(t, stub2)
		builder2.vision = []string{"custom-vision"}
		backend2 := builder2.backend()
		req := sampleRequest()
		req.Model = review.Model{ID: "custom-vision"}
		req.Context.Attachments = []review.Attachment{{
			Name: "first.png", MediaType: "image/png", Path: firstPath, SizeBytes: int64(len(firstData)),
		}}
		if _, err := backend2.Execute(context.Background(), req, review.NopObserver); err != nil {
			t.Fatalf("custom vision Execute: %v", err)
		}
	})

	t.Run("malformed image fails closed", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		badPath := filepath.Join(t.TempDir(), "bad.png")
		if err := os.WriteFile(badPath, []byte("not an image"), 0o600); err != nil {
			t.Fatal(err)
		}
		req := sampleRequest()
		req.Context.Attachments = []review.Attachment{{
			Name: "bad.png", MediaType: "image/png", Path: badPath, SizeBytes: 12,
		}}
		_, err := backend2.Execute(context.Background(), req, review.NopObserver)
		if !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("error = %v, want invalid request", err)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("malformed image should not invoke codex exec")
		}
	})

	t.Run("mismatched digest fails closed", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		req := sampleRequest()
		req.Context.Attachments = []review.Attachment{{
			Name: "first.png", MediaType: "image/png", Path: firstPath, SizeBytes: int64(len(firstData)), SHA256: strings.Repeat("0", 64),
		}}
		_, err := backend2.Execute(context.Background(), req, review.NopObserver)
		if !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("error = %v, want invalid request", err)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("bad digest should not invoke codex exec")
		}
	})

	t.Run("unsupported media fails closed", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		req := sampleRequest()
		req.Context.Attachments = []review.Attachment{{
			Name: "first.png", MediaType: "image/gif", Path: firstPath, SizeBytes: int64(len(firstData)),
		}}
		_, err := backend2.Execute(context.Background(), req, review.NopObserver)
		if !errors.Is(err, ErrUnsupportedMedia) {
			t.Fatalf("error = %v, want ErrUnsupportedMedia", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnsupported {
			t.Fatalf("class = %s, want unsupported", class)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("unsupported media should not invoke codex exec")
		}
	})
}

func TestExecuteAuthenticationSelection(t *testing.T) {
	t.Run("profile auth copied without config", func(t *testing.T) {
		stub := newStub(t)
		builder := newTestOptions(t, stub)
		builder.auth = AuthOptions{UseProfile: true}
		builder.source = testSource(builder.home, t.TempDir())
		if err := os.MkdirAll(filepath.Join(builder.home, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		authData := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"profile-token-secret-999"}}`)
		if err := os.WriteFile(filepath.Join(builder.home, ".codex", "auth.json"), authData, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(builder.home, ".codex", "config.toml"), []byte("model = \"host-secret-model\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		backend := builder.backend()
		if _, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		record, ok := stub.record()
		if !ok {
			t.Fatal("no exec record")
		}
		if !record.CodexAuth.Exists || record.CodexAuth.Content != string(authData) {
			t.Fatalf("copied auth.json = %+v", record.CodexAuth)
		}
		if runtime.GOOS != "windows" && record.CodexAuth.Mode != 0o600 {
			t.Fatalf("auth.json mode = %o, want 600", record.CodexAuth.Mode)
		}
		if strings.Contains(record.CodexConfig.Content, "host-secret-model") {
			t.Fatalf("host config leaked: %s", record.CodexConfig.Content)
		}
		if _, ok := envValue(record.Env, "OPENAI_API_KEY"); ok {
			t.Fatal("env auth should not be present when only profile auth is selected")
		}
		// Host auth remains intact.
		if data, err := os.ReadFile(filepath.Join(builder.home, ".codex", "auth.json")); err != nil || string(data) != string(authData) {
			t.Fatalf("host auth modified: %v", err)
		}
	})

	t.Run("missing profile auth", func(t *testing.T) {
		stub := newStub(t)
		builder := newTestOptions(t, stub)
		builder.auth = AuthOptions{UseProfile: true}
		builder.source = testSource(builder.home, t.TempDir())
		backend := builder.backend()
		err := backend.Doctor(context.Background(), review.Model{ID: "gpt-5-codex"})
		if !errors.Is(err, ErrMissingAuth) {
			t.Fatalf("error = %v, want ErrMissingAuth", err)
		}
	})

	t.Run("profile auth token redacted from failure", func(t *testing.T) {
		stub := newStub(t)
		stub.write("exit", "1")
		stub.write("stderr", "fatal: invalid credential profile-token-secret-999\n")
		builder := newTestOptions(t, stub)
		builder.auth = AuthOptions{UseProfile: true}
		builder.source = testSource(builder.home, t.TempDir())
		if err := os.MkdirAll(filepath.Join(builder.home, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(builder.home, ".codex", "auth.json"), []byte(`{"tokens":{"access_token":"profile-token-secret-999"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		backend := builder.backend()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if err == nil {
			t.Fatal("expected failure")
		}
		if strings.Contains(err.Error(), "profile-token-secret-999") {
			t.Fatalf("error leaked profile token: %v", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnavailable {
			t.Fatalf("class = %s, want unavailable", class)
		}
		record, ok := stub.record()
		if !ok {
			t.Fatal("no exec record")
		}
		if _, err := os.Stat(record.Cwd); !os.IsNotExist(err) {
			t.Fatal("private root not cleaned after auth failure")
		}
	})

	t.Run("explicit credentials are forwarded", func(t *testing.T) {
		stub := newStub(t)
		builder := newTestOptions(t, stub)
		builder.auth = AuthOptions{Credentials: map[string]string{"OPENAI_API_KEY": "explicit-secret-8888"}}
		builder.source = testSource(builder.home, t.TempDir())
		backend := builder.backend()
		if _, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		record, _ := stub.record()
		if value, ok := envValue(record.Env, "OPENAI_API_KEY"); !ok || value != "explicit-secret-8888" {
			t.Fatalf("explicit credential not forwarded")
		}
	})
}

func TestExecuteFailureModes(t *testing.T) {
	t.Run("stderr separated on success", func(t *testing.T) {
		stub := newStub(t)
		stub.write("stderr", "warning only\n")
		backend := newTestOptions(t, stub).backend()
		result, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if strings.Contains(result.Markdown, "warning only") {
			t.Fatal("stderr mixed into result")
		}
	})

	t.Run("nonzero exit redacts stderr", func(t *testing.T) {
		stub := newStub(t)
		stub.write("exit", "2")
		stub.write("stderr", "boom sk-test-secret-123456\n")
		backend := newTestOptions(t, stub).backend()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if err == nil {
			t.Fatal("expected error")
		}
		if class := review.ErrorClassOf(err); class != review.ClassUnavailable {
			t.Fatalf("class = %s, want unavailable", class)
		}
		if strings.Contains(err.Error(), "sk-test-secret-123456") {
			t.Fatalf("error leaked secret: %v", err)
		}
		if !strings.Contains(err.Error(), "<redacted>") {
			t.Fatalf("expected redacted diagnostic, got %v", err)
		}
	})

	t.Run("malformed event stream", func(t *testing.T) {
		stub := newStub(t)
		stub.write("stdout", "not-json\n")
		backend := newTestOptions(t, stub).backend()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if !errors.Is(err, ErrMalformedEvents) {
			t.Fatalf("error = %v, want ErrMalformedEvents", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassIncomplete {
			t.Fatalf("class = %s, want incomplete", class)
		}
	})

	t.Run("missing turn completion", func(t *testing.T) {
		stub := newStub(t)
		stub.write("stdout", `{"type":"item.completed","item":{"type":"agent_message","text":"hello"}}`+"\n")
		backend := newTestOptions(t, stub).backend()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if !errors.Is(err, ErrMalformedEvents) {
			t.Fatalf("error = %v, want ErrMalformedEvents", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassIncomplete {
			t.Fatalf("class = %s, want incomplete", class)
		}
	})

	t.Run("failed turn event", func(t *testing.T) {
		stub := newStub(t)
		stub.write("stdout", `{"type":"turn.failed","error":{"message":"upstream rejected sk-test-secret-123456"}}`+"\n")
		backend := newTestOptions(t, stub).backend()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if !errors.Is(err, ErrTurnFailed) {
			t.Fatalf("error = %v, want ErrTurnFailed", err)
		}
		if strings.Contains(err.Error(), "sk-test-secret-123456") {
			t.Fatalf("failed turn error leaked credential: %v", err)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*stubScenario)
	}{
		{"missing final output", func(s *stubScenario) { s.remove("last") }},
		{"empty final output", func(s *stubScenario) { s.write("last", "") }},
		{"blank final output", func(s *stubScenario) { s.write("last", " \n\t\n") }},
		{"invalid utf8 final output", func(s *stubScenario) { s.writeBytes("last", []byte{0xff, 0xfe, 0xfd}) }},
		{"nul final output", func(s *stubScenario) { s.writeBytes("last", []byte("hello\x00world")) }},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t)
			tc.mutate(stub)
			backend := newTestOptions(t, stub).backend()
			_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
			if !errors.Is(err, ErrMalformedOutput) {
				t.Fatalf("error = %v, want ErrMalformedOutput", err)
			}
			if class := review.ErrorClassOf(err); class != review.ClassIncomplete {
				t.Fatalf("class = %s, want incomplete", class)
			}
			record, ok := stub.record()
			if !ok {
				t.Fatal("no exec record")
			}
			if _, err := os.Stat(record.Cwd); !os.IsNotExist(err) {
				t.Fatal("private root not cleaned after malformed output")
			}
		})
	}
}

func TestExecuteTimeoutAndCancellation(t *testing.T) {
	t.Run("timeout kills process and cleans up", func(t *testing.T) {
		stub := newStub(t)
		stub.write("sleep_ms", "5000")
		builder := newTestOptions(t, stub)
		builder.modify = func(opts *Options) {
			opts.DefaultTimeout = 150 * time.Millisecond
		}
		backend := builder.backend()
		start := time.Now()
		_, err := backend.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if err == nil {
			t.Fatal("expected timeout error")
		}
		if class := review.ErrorClassOf(err); class != review.ClassTimeout {
			t.Fatalf("class = %s, want timeout: %v", class, err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}
		record, ok := stub.record()
		if !ok {
			t.Fatal("no exec record")
		}
		if _, err := os.Stat(record.Cwd); !os.IsNotExist(err) {
			t.Fatal("private root not cleaned after timeout")
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		stub := newStub(t)
		stub.write("sleep_ms", "5000")
		backend := newTestOptions(t, stub).backend()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := backend.Execute(ctx, sampleRequest(), review.NopObserver)
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if class := review.ErrorClassOf(err); class != review.ClassCanceled {
			t.Fatalf("class = %s, want canceled: %v", class, err)
		}
		if _, ok := stub.record(); ok {
			t.Fatal("canceled context should not launch exec")
		}
	})
}

func TestExecuteModelEffortAndLimits(t *testing.T) {
	stub := newStub(t)
	builder := newTestOptions(t, stub)
	backend := builder.backend()
	request := sampleRequest()
	request.Model = review.Model{Provider: "openai", ID: "openai/gpt-5-codex", Effort: "MINIMAL"}
	if _, err := backend.Execute(context.Background(), request, review.NopObserver); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	record, _ := stub.record()
	if model, _ := record.argAfter("--model"); model != "gpt-5-codex" {
		t.Fatalf("model = %q", model)
	}
	configValue, ok := record.argAfter("-c")
	if !ok || configValue != `model_reasoning_effort="minimal"` {
		t.Fatalf("effort config = %q, ok=%v, args=%v", configValue, ok, record.Args)
	}

	t.Run("invalid effort rejected before exec", func(t *testing.T) {
		stub2 := newStub(t)
		backend2 := newTestOptions(t, stub2).backend()
		request := sampleRequest()
		request.Model.Effort = "extreme"
		_, err := backend2.Execute(context.Background(), request, review.NopObserver)
		if !errors.Is(err, ErrInvalidEffort) {
			t.Fatalf("error = %v, want ErrInvalidEffort", err)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("invalid effort should not invoke codex exec")
		}
	})

	t.Run("timeout above capability max rejected", func(t *testing.T) {
		stub2 := newStub(t)
		builder2 := newTestOptions(t, stub2)
		builder2.modify = func(opts *Options) { opts.MaxTimeoutSeconds = 10 }
		backend2 := builder2.backend()
		request := sampleRequest()
		request.TimeoutSeconds = 11
		_, err := backend2.Execute(context.Background(), request, review.NopObserver)
		if !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("error = %v, want invalid request", err)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("oversized timeout should not invoke codex exec")
		}
	})

	t.Run("input size limit rejected", func(t *testing.T) {
		stub2 := newStub(t)
		builder2 := newTestOptions(t, stub2)
		builder2.modify = func(opts *Options) { opts.MaxInputBytes = 16 }
		backend2 := builder2.backend()
		_, err := backend2.Execute(context.Background(), sampleRequest(), review.NopObserver)
		if !errors.Is(err, ErrInputTooLarge) {
			t.Fatalf("error = %v, want ErrInputTooLarge", err)
		}
		if class := review.ErrorClassOf(err); class != review.ClassInvalidRequest {
			t.Fatalf("class = %s, want invalid_request", class)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("oversized input should not invoke codex exec")
		}
	})

	t.Run("attachment count limit rejected", func(t *testing.T) {
		stub2 := newStub(t)
		builder2 := newTestOptions(t, stub2)
		builder2.modify = func(opts *Options) { opts.MaxAttachments = 1 }
		backend2 := builder2.backend()
		path := filepath.Join(t.TempDir(), "one.png")
		data := writePNG(t, path)
		attachment := review.Attachment{Name: "one.png", MediaType: "image/png", Path: path, SizeBytes: int64(len(data))}
		request := sampleRequest()
		request.Context.Attachments = []review.Attachment{attachment, attachment}
		_, err := backend2.Execute(context.Background(), request, review.NopObserver)
		if !errors.Is(err, ErrInputTooLarge) {
			t.Fatalf("error = %v, want ErrInputTooLarge", err)
		}
		if _, ok := stub2.record(); ok {
			t.Fatal("oversized attachment list should not invoke codex exec")
		}
	})
}

const stubSource = `package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type imageInfo struct {
	Path   string ` + "`json:\"path\"`" + `
	Exists bool   ` + "`json:\"exists\"`" + `
	Size   int    ` + "`json:\"size\"`" + `
	SHA256 string ` + "`json:\"sha256\"`" + `
}

type fileState struct {
	Exists  bool   ` + "`json:\"exists\"`" + `
	Mode    uint32 ` + "`json:\"mode\"`" + `
	Content string ` + "`json:\"content\"`" + `
}

type record struct {
	Args              []string    ` + "`json:\"args\"`" + `
	Cwd               string      ` + "`json:\"cwd\"`" + `
	Env               []string    ` + "`json:\"env\"`" + `
	Stdin             string      ` + "`json:\"stdin\"`" + `
	Exit              int         ` + "`json:\"exit\"`" + `
	Images            []imageInfo ` + "`json:\"images\"`" + `
	OutputLastMessage string      ` + "`json:\"output_last_message\"`" + `
	CwdEntries        []string    ` + "`json:\"cwd_entries\"`" + `
	CwdHasGit         bool        ` + "`json:\"cwd_has_git\"`" + `
	CodexConfig       fileState   ` + "`json:\"codex_config\"`" + `
	CodexAuth         fileState   ` + "`json:\"codex_auth\"`" + `
}

func baseDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

func readScenario(name string) ([]byte, bool) {
	data, err := os.ReadFile(filepath.Join(baseDir(), name))
	if err != nil {
		return nil, false
	}
	return data, true
}

func scenarioString(name, fallback string) string {
	data, ok := readScenario(name)
	if !ok {
		return fallback
	}
	return string(data)
}

func scenarioInt(name string, fallback int) int {
	data, ok := readScenario(name)
	if !ok {
		return fallback
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return fallback
	}
	return value
}

func readFileState(path string) fileState {
	info, err := os.Stat(path)
	if err != nil {
		return fileState{}
	}
	data, _ := os.ReadFile(path)
	return fileState{Exists: true, Mode: uint32(info.Mode().Perm()), Content: string(data)}
}

func main() {
	args := os.Args[1:]
	dir := baseDir()
	if len(args) == 1 && args[0] == "--version" {
		if data, ok := readScenario("version"); ok {
			_, _ = os.Stdout.Write(data)
		}
		if data, ok := readScenario("version_stderr"); ok {
			_, _ = os.Stderr.Write(data)
		}
		os.Exit(scenarioInt("version_exit", 0))
	}
	if len(args) >= 2 && args[0] == "exec" && (args[1] == "--help" || args[1] == "-h") {
		if data, ok := readScenario("help"); ok {
			_, _ = os.Stdout.Write(data)
		}
		if data, ok := readScenario("help_stderr"); ok {
			_, _ = os.Stderr.Write(data)
		}
		os.Exit(scenarioInt("help_exit", 0))
	}

	lastPath := ""
	var images []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--output-last-message":
			if i+1 < len(args) {
				lastPath = args[i+1]
				i++
			}
		case "--image":
			if i+1 < len(args) {
				images = append(images, args[i+1])
				i++
			}
		case "--cd":
			if i+1 < len(args) {
				i++
			}
		}
	}
	imageInfos := make([]imageInfo, 0, len(images))
	for _, path := range images {
		info := imageInfo{Path: path}
		if data, err := os.ReadFile(path); err == nil {
			sum := sha256.Sum256(data)
			info.Exists = true
			info.Size = len(data)
			info.SHA256 = hex.EncodeToString(sum[:])
		}
		imageInfos = append(imageInfos, info)
	}
	stdinData, _ := io.ReadAll(os.Stdin)
	cwd, _ := os.Getwd()
	entries, _ := os.ReadDir(cwd)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	_, gitErr := os.Lstat(filepath.Join(cwd, ".git"))
	home := os.Getenv("HOME")
	codexDir := filepath.Join(home, ".codex")
	rec := record{
		Args:              args,
		Cwd:               cwd,
		Env:               os.Environ(),
		Stdin:             string(stdinData),
		Exit:              scenarioInt("exit", 0),
		Images:            imageInfos,
		OutputLastMessage: lastPath,
		CwdEntries:        names,
		CwdHasGit:         gitErr == nil,
		CodexConfig:       readFileState(filepath.Join(codexDir, "config.toml")),
		CodexAuth:         readFileState(filepath.Join(codexDir, "auth.json")),
	}
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err == nil {
		_ = os.WriteFile(filepath.Join(dir, "record.json"), encoded, 0644)
	}
	if ms := scenarioInt("sleep_ms", 0); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
	if lastPath != "" {
		if data, ok := readScenario("last"); ok {
			_ = os.WriteFile(lastPath, data, 0644)
		}
	}
	if data, ok := readScenario("stdout"); ok {
		_, _ = os.Stdout.Write(data)
	}
	if data, ok := readScenario("stderr"); ok {
		_, _ = os.Stderr.Write(data)
	}
	fmt.Fprint(io.Discard, "")
	os.Exit(rec.Exit)
}
`

func TestExplicitlyEmptySourceIgnoresHostEnvironment(t *testing.T) {
	hostSecrets := map[string]string{
		"OPENAI_API_KEY":   "host-codex-openai-secret",
		"CODEX_API_KEY":    "host-codex-key-secret",
		"DEEPSEEK_API_KEY": "host-codex-deepseek-secret",
	}
	for name, value := range hostSecrets {
		t.Setenv(name, value)
	}
	backend, err := New(Options{
		Source:     []string{},
		Home:       t.TempDir(),
		TempParent: t.TempDir(),
		Auth: AuthOptions{
			EnvNames: []string{"OPENAI_API_KEY", "CODEX_API_KEY", "DEEPSEEK_API_KEY"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if backend.source == nil || len(backend.source) != 0 {
		t.Fatalf("source = %#v, want non-nil empty slice", backend.source)
	}
	env, err := backend.buildBaseEnvironment()
	if err != nil {
		t.Fatalf("buildBaseEnvironment: %v", err)
	}
	defer env.Close()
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
