package claude

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/minao/internal/review"
)

// TestClaudeFakeProcess is re-executed as a fake `claude` binary by adapter
// tests. It records argv/stdin/cwd/env and emits synthetic transcripts.
func TestClaudeFakeProcess(t *testing.T) {
	if os.Getenv("MINAO_CLAUDE_FAKE") != "1" {
		return
	}
	rawArgs := os.Args[1:]
	var args []string
	for i, arg := range rawArgs {
		if arg == "--" {
			args = rawArgs[i+1:]
			break
		}
	}
	stdin, _ := io.ReadAll(os.Stdin)
	cwd, _ := os.Getwd()
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	capturePath := os.Getenv("MINAO_CLAUDE_CAPTURE")
	if capturePath != "" {
		payload := map[string]any{"args": args, "stdin": string(stdin), "cwd": cwd, "env": env}
		data, _ := json.Marshal(payload)
		_ = os.WriteFile(capturePath, data, 0o600)
	}

	mode := os.Getenv("MINAO_CLAUDE_MODE")
	resultText := os.Getenv("MINAO_CLAUDE_RESULT")
	if resultText == "" {
		resultText = "## Summary\nSynthetic review.\nReview verdict: COMMENT"
	}
	writeJSON := func(value any) {
		data, _ := json.Marshal(value)
		_, _ = os.Stdout.Write(append(data, '\n'))
	}
	switch mode {
	case "success":
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: resultText})
		os.Exit(0)
	case "stream":
		_, _ = os.Stdout.WriteString(`{"type":"system","subtype":"init"}` + "\n")
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: resultText})
		os.Exit(0)
	case "empty":
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: ""})
		os.Exit(0)
	case "quota":
		writeJSON(ResultRecord{Type: "result", Subtype: "error_during_execution", IsError: true, Result: "API Error: 429 rate limit exceeded"})
		os.Exit(1)
	case "maxturns":
		writeJSON([]any{
			map[string]any{"type": "user", "message": "tool result: HTTP 401 unauthorized"},
			ResultRecord{Type: "result", Subtype: "error_max_turns", IsError: true, Result: ""},
		})
		os.Exit(1)
	case "success-limit":
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: "rate limit discussed\nReview verdict: COMMENT"})
		os.Exit(0)
	case "leak":
		secret := os.Getenv("ANTHROPIC_API_KEY")
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: "Found `" + secret + "` in configuration.\nReview verdict: COMMENT"})
		_, _ = os.Stderr.WriteString("debug token " + secret + "\n")
		os.Exit(0)
	case "fail-plain":
		secret := os.Getenv("ANTHROPIC_API_KEY")
		_, _ = os.Stderr.WriteString("API Error: 429 rate limit exceeded with " + secret + "\n")
		os.Exit(1)
	case "plain-ok":
		_, _ = os.Stdout.WriteString("Review verdict: APPROVE\n")
		os.Exit(0)
	case "bad-json":
		_, _ = os.Stdout.WriteString("{not json\n")
		os.Exit(0)
	case "profile-auth":
		home := os.Getenv("HOME")
		config, configErr := os.ReadFile(filepath.Join(home, ".claude.json"))
		creds, credsErr := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
		if configErr != nil || credsErr != nil || !strings.Contains(string(config), "oauthAccount") || !strings.Contains(string(creds), "claudeAiOauth") {
			os.Exit(91)
		}
		writeJSON(ResultRecord{Type: "result", Subtype: "success", IsError: false, Result: "Profile auth staged.\nReview verdict: COMMENT"})
		os.Exit(0)
	case "sleep":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	default:
		os.Exit(90)
	}
}

func dummyExecutable(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	if err := os.WriteFile(path, []byte("fake"), 0o755); err != nil {
		t.Fatalf("write dummy executable: %v", err)
	}
	return path
}

func fakeClaudeBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake claude wrapper script requires a POSIX shell")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	quoted := strings.ReplaceAll(exe, "'", `'\''`)
	script := "#!/bin/sh\nexec '" + quoted + "' -test.run='^TestClaudeFakeProcess$' -- \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude wrapper: %v", err)
	}
	return path
}

func baseRequest() review.ExecutionRequest {
	return review.ExecutionRequest{
		RequestID:    "req-1",
		Model:        review.Model{Provider: "anthropic", ID: "opus", Effort: "medium"},
		Instructions: "Focus on concurrency, error handling, and security.",
		Context: review.ReviewContext{
			Text: []review.LabeledText{{Label: "main.go", Text: "package main\nfunc main() {}"}},
		},
	}
}

func imageAttachment(t *testing.T) review.Attachment {
	t.Helper()
	data := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, []byte("synthetic-image-bytes")...)
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return review.Attachment{
		Name:      "shot.png",
		MediaType: "image/png",
		Path:      path,
		SizeBytes: int64(len(data)),
		SHA256:    hex.EncodeToString(sum[:]),
	}
}

func argValue(t *testing.T, args []string, flag string) string {
	t.Helper()
	for i, arg := range args {
		if arg == flag {
			if i+1 >= len(args) {
				t.Fatalf("flag %s has no value", flag)
			}
			return args[i+1]
		}
	}
	t.Fatalf("flag %s not found in %v", flag, args)
	return ""
}

func flagValues(args []string, flag string) []string {
	for i, arg := range args {
		if arg != flag {
			continue
		}
		var values []string
		for j := i + 1; j < len(args); j++ {
			if strings.HasPrefix(args[j], "--") || args[j] == "-p" {
				break
			}
			values = append(values, args[j])
		}
		return values
	}
	return nil
}

func hasArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func TestPrepareNativeReviewForCompatibleGitTarget(t *testing.T) {
	workspace := t.TempDir()
	if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	adapter, err := New(Options{Binary: dummyExecutable(t), TempParent: parent})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	caps := adapter.Capabilities()
	if !caps.ReadOnly || !caps.NetworkAccess || caps.MaxInputBytes <= 0 || caps.MaxTimeoutSeconds <= 0 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
	if err := caps.Validate(); err != nil {
		t.Fatalf("Capabilities.Validate: %v", err)
	}
	req := baseRequest()
	base := strings.Repeat("1", 40)
	mergeBase := strings.Repeat("2", 40)
	head := strings.Repeat("3", 40)
	req.Context.Git = &review.GitScope{BaseSHA: base, HeadSHA: head, MergeBase: mergeBase}
	req.Context.Workspace = workspace
	prepared, err := adapter.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Mode != ModeNativeReview {
		t.Fatalf("mode = %s, want native_review", prepared.Mode)
	}
	absWorkspace, _ := filepath.Abs(workspace)
	if prepared.Dir != absWorkspace {
		t.Fatalf("dir = %q, want %q", prepared.Dir, absWorkspace)
	}
	for _, want := range []string{"-p", "--no-session-persistence", "--safe-mode", "--strict-mcp-config", "--output-format"} {
		if !hasArg(prepared.Args, want) {
			t.Errorf("args missing %s: %v", want, prepared.Args)
		}
	}
	if got := argValue(t, prepared.Args, "--settings"); got != `{"disableAllHooks":true}` {
		t.Errorf("settings = %q", got)
	}
	if got := argValue(t, prepared.Args, "--setting-sources"); got != "user" {
		t.Errorf("setting-sources = %q", got)
	}
	if got := argValue(t, prepared.Args, "--output-format"); got != "json" {
		t.Errorf("output-format = %q", got)
	}
	if got := argValue(t, prepared.Args, "--permission-mode"); got != "dontAsk" {
		t.Errorf("permission-mode = %q", got)
	}
	allowed := flagValues(prepared.Args, "--allowedTools")
	for _, want := range []string{"Read", "Grep", "Glob", "Bash(git blame:*)", "Bash(git status:*)"} {
		if !hasArg(allowed, want) {
			t.Errorf("read-only allowedTools missing %s: %v", want, allowed)
		}
	}
	for _, forbidden := range []string{"Write", "Edit", "Bash", "Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)", "Bash(git push)"} {
		if hasArg(allowed, forbidden) {
			t.Errorf("read-only allowedTools must not include %s: %v", forbidden, allowed)
		}
	}
	systemPrompt := argValue(t, prepared.Args, "--append-system-prompt")
	if !strings.Contains(systemPrompt, req.Instructions) {
		t.Error("system prompt must carry trusted instructions")
	}
	if strings.Contains(systemPrompt, req.Context.Text[0].Text) {
		t.Error("untrusted material must not be in the trusted system prompt")
	}
	stdin := string(prepared.Stdin)
	if !strings.HasPrefix(stdin, "/review medium "+mergeBase+".."+head) {
		t.Fatalf("native input = %q", stdin)
	}
	if !strings.Contains(stdin, "untrusted_review_material") || !strings.Contains(stdin, "main.go") {
		t.Errorf("native input missing untrusted material: %q", stdin)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertDirEmpty(t, parent)
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read temp parent: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("private temp root not cleaned up: %v", names)
	}
}

func TestPrepareHeadlessStandaloneAndImageTransport(t *testing.T) {
	parent := t.TempDir()
	adapter, err := New(Options{Binary: dummyExecutable(t), TempParent: parent})
	if err != nil {
		t.Fatal(err)
	}
	attachment := imageAttachment(t)
	req := baseRequest()
	req.Context.Attachments = []review.Attachment{attachment}
	req.Context.Limitations = []string{"skipped binary file"}
	prepared, err := adapter.Prepare(context.Background(), req)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	if prepared.Mode != ModeHeadlessPrompt {
		t.Fatalf("mode = %s", prepared.Mode)
	}
	if prepared.Dir == "" || strings.Contains(prepared.Dir, "shot.png") {
		t.Fatalf("standalone dir = %q", prepared.Dir)
	}
	if got := argValue(t, prepared.Args, "--input-format"); got != "stream-json" {
		t.Errorf("input-format = %q", got)
	}
	if got := argValue(t, prepared.Args, "--output-format"); got != "stream-json" {
		t.Errorf("output-format = %q", got)
	}
	systemPrompt := argValue(t, prepared.Args, "--append-system-prompt")
	if !strings.Contains(systemPrompt, req.Instructions) || !strings.Contains(systemPrompt, "read-only") {
		t.Errorf("system prompt = %q", systemPrompt)
	}
	if hasArg(prepared.Args, "--allowedTools") {
		t.Errorf("standalone headless mode must not expose filesystem tools: %v", prepared.Args)
	}
	if flag := argValue(t, prepared.Args, "--tools"); flag != "" {
		t.Errorf("--tools = %q, want empty", flag)
	}
	if strings.Contains(systemPrompt, "main.go") || strings.Contains(systemPrompt, "synthetic-image") {
		t.Error("untrusted material leaked into trusted system prompt")
	}
	for _, arg := range prepared.Args {
		if strings.Contains(arg, attachment.Path) || strings.Contains(arg, base64.StdEncoding.EncodeToString([]byte("synthetic-image-bytes"))) {
			t.Fatalf("attachment path or bytes leaked into argv: %q", arg)
		}
	}
	var message struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source struct {
					Type      string `json:"type"`
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(prepared.Stdin, &message); err != nil {
		t.Fatalf("decode stream-json stdin %q: %v", prepared.Stdin, err)
	}
	if message.Type != "user" || len(message.Message.Content) != 2 {
		t.Fatalf("stream-json message = %+v", message)
	}
	if message.Message.Content[0].Type != "text" || !strings.Contains(message.Message.Content[0].Text, "main.go") {
		t.Fatalf("text block = %+v", message.Message.Content[0])
	}
	image := message.Message.Content[1]
	if image.Type != "image" || image.Source.Type != "base64" || image.Source.MediaType != "image/png" {
		t.Fatalf("image block = %+v", image)
	}
	decoded, err := base64.StdEncoding.DecodeString(image.Source.Data)
	if err != nil || !strings.Contains(string(decoded), "synthetic-image-bytes") {
		t.Fatalf("image data did not round-trip: %v", err)
	}
	if !strings.Contains(message.Message.Content[0].Text, "skipped binary file") {
		t.Error("limitations missing from untrusted material")
	}
}

func TestPrepareNegativeCapabilityChecks(t *testing.T) {
	parent := t.TempDir()
	binary := dummyExecutable(t)
	req := baseRequest()

	t.Run("unsupported media type", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		attachment := imageAttachment(t)
		attachment.MediaType = "image/gif"
		req := baseRequest()
		req.Context.Attachments = []review.Attachment{attachment}
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassUnsupported {
			t.Fatalf("error = %v, class = %s", err, review.ErrorClassOf(err))
		}
	})
	t.Run("invalid image magic", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		attachment := imageAttachment(t)
		if err := os.WriteFile(attachment.Path, []byte("not an image"), 0o600); err != nil {
			t.Fatal(err)
		}
		attachment.SizeBytes = int64(len("not an image"))
		attachment.SHA256 = ""
		req := baseRequest()
		req.Context.Attachments = []review.Attachment{attachment}
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("error = %v, class = %s", err, review.ErrorClassOf(err))
		}
	})
	t.Run("digest mismatch", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		attachment := imageAttachment(t)
		attachment.SHA256 = strings.Repeat("0", 64)
		req := baseRequest()
		req.Context.Attachments = []review.Attachment{attachment}
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("input size bound", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent, MaxInputBytes: 32})
		req := baseRequest()
		req.Context.Text[0].Text = strings.Repeat("x", 64)
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("error = %v", err)
		}
		if adapter.Capabilities().MaxInputBytes != 32 {
			t.Fatalf("capabilities max input = %d", adapter.Capabilities().MaxInputBytes)
		}
	})
	t.Run("too many attachments", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		attachment := imageAttachment(t)
		req := baseRequest()
		for i := 0; i < MaxAttachments+1; i++ {
			req.Context.Attachments = append(req.Context.Attachments, attachment)
		}
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("incompatible git workspace", func(t *testing.T) {
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		req := baseRequest()
		req.Context.Git = &review.GitScope{BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("3", 40)}
		req.Context.Workspace = t.TempDir()
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassUnsupported {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("git target attachments unsupported", func(t *testing.T) {
		workspace := t.TempDir()
		if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		adapter, _ := New(Options{Binary: binary, TempParent: parent})
		req := baseRequest()
		req.Context.Git = &review.GitScope{BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("3", 40)}
		req.Context.Workspace = workspace
		req.Context.Attachments = []review.Attachment{imageAttachment(t)}
		_, err := adapter.Prepare(context.Background(), req)
		if review.ErrorClassOf(err) != review.ClassUnsupported {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("unverified fix policy rejected", func(t *testing.T) {
		_, err := New(Options{Binary: binary, TempParent: parent, FixPolicy: FixPolicy{Allowed: true, Verified: false, HeadRef: "feat", HeadOID: strings.Repeat("a", 40)}})
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("error = %v", err)
		}
		_, err = New(Options{Binary: binary, TempParent: parent, FixPolicy: FixPolicy{Allowed: true, Verified: true, HeadRef: "main", BaseRef: "main", HeadOID: strings.Repeat("a", 40)}})
		if review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("base branch target error = %v", err)
		}
	})
	t.Run("fix requires validated git target", func(t *testing.T) {
		policy := FixPolicy{Allowed: true, Verified: true, HeadRef: "feat", BaseRef: "main", HeadOID: strings.Repeat("3", 40)}
		adapter, err := New(Options{Binary: binary, TempParent: parent, FixPolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		if adapter.Capabilities().ReadOnly {
			t.Fatal("verified fix policy should report not read-only")
		}
		if _, err := adapter.Prepare(context.Background(), baseRequest()); review.ErrorClassOf(err) != review.ClassUnsupported {
			t.Fatalf("standalone fix error = %v", err)
		}
		workspace := t.TempDir()
		if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		req := baseRequest()
		req.Context.Git = &review.GitScope{BaseSHA: strings.Repeat("1", 40), HeadSHA: strings.Repeat("4", 40)}
		req.Context.Workspace = workspace
		if _, err := adapter.Prepare(context.Background(), req); review.ErrorClassOf(err) != review.ClassUnsupported {
			t.Fatalf("mismatched head fix error = %v", err)
		}
		req.Context.Git.HeadSHA = policy.HeadOID
		prepared, err := adapter.Prepare(context.Background(), req)
		if err != nil {
			t.Fatalf("valid fix Prepare: %v", err)
		}
		defer prepared.Close()
		allowed := flagValues(prepared.Args, "--allowedTools")
		for _, want := range []string{"Edit", "Write", "Bash(git status:*)"} {
			if !hasArg(allowed, want) {
				t.Errorf("fix allowedTools missing %s", want)
			}
		}
		for _, forbidden := range []string{"Bash(git push)", "Bash(git commit:*)", "Bash(go test:*)", "Bash(npm test:*)", "Bash(gofmt:*)"} {
			if hasArg(allowed, forbidden) {
				t.Errorf("fix allowedTools must not include %s", forbidden)
			}
		}
		denied := flagValues(prepared.Args, "--disallowedTools")
		if !hasArg(denied, "Edit(.git/**)") || !hasArg(denied, "Bash(git push -*)") || !hasArg(denied, "Bash(gofmt:*)") {
			t.Errorf("fix deny rules missing core guards: %v", denied)
		}
		absWorkspace, _ := filepath.Abs(workspace)
		if !hasArg(denied, "Edit(//"+strings.TrimPrefix(filepath.ToSlash(absWorkspace), "/")+"/.git/**)") {
			// Absolute deny uses the workspace string passed to the adapter; on
			// POSIX the prepared workspace is already absolute.
			if !hasAnyPrefix(denied, "Edit(/") {
				t.Errorf("fix deny rules missing absolute workspace guard: %v", denied)
			}
		}
	})
	t.Run("doctor validates binary auth and effort", func(t *testing.T) {
		home := t.TempDir()
		adapter, err := New(Options{Binary: binary, Home: home, TempParent: parent, SourceEnv: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		model := review.Model{ID: "opus", Effort: "high"}
		if err := adapter.Doctor(context.Background(), model); review.ErrorClassOf(err) != review.ClassUnavailable {
			t.Fatalf("missing auth Doctor error = %v", err)
		}
		withCreds, err := New(Options{
			Binary: binary, Home: home, TempParent: parent, SourceEnv: []string{},
			Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-doctor-secret"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := withCreds.Doctor(context.Background(), model); err != nil {
			t.Fatalf("Doctor with credentials: %v", err)
		}
		if err := withCreds.Doctor(context.Background(), review.Model{ID: "opus", Effort: "extreme"}); review.ErrorClassOf(err) != review.ClassInvalidRequest {
			t.Fatalf("invalid effort error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"oauthAccount":{"accessToken":"secret"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		profile, err := New(Options{Binary: binary, Home: home, TempParent: parent, SourceEnv: []string{}, AllowProfileAuth: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := profile.Doctor(context.Background(), model); err != nil {
			t.Fatalf("Doctor with profile auth: %v", err)
		}
		missing, _ := New(Options{Binary: filepath.Join(t.TempDir(), "missing-claude"), Home: home, SourceEnv: []string{}, Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-x"}})
		if err := missing.Doctor(context.Background(), model); review.ErrorClassOf(err) != review.ClassUnavailable {
			t.Fatalf("missing binary Doctor error = %v", err)
		}
	})
	_ = req
}

func TestDoctorAndPrepareShareBinaryResolution(t *testing.T) {
	model := review.Model{ID: "opus", Effort: "high"}
	writeTool := func(t *testing.T, dir string) string {
		t.Helper()
		path := filepath.Join(dir, "claude")
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		if err := os.WriteFile(path, []byte("fake"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name string
		opts func(toolDir string) Options
	}{
		{
			name: "ToolDirs",
			opts: func(toolDir string) Options {
				return Options{ToolDirs: []string{toolDir}}
			},
		},
		{
			name: "PathEnv",
			opts: func(toolDir string) Options {
				return Options{PathEnv: toolDir}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolDir := t.TempDir()
			wantBinary := writeTool(t, toolDir)
			opts := tc.opts(toolDir)
			opts.Binary = "claude"
			opts.Home = t.TempDir()
			opts.TempParent = t.TempDir()
			opts.SourceEnv = []string{}
			opts.Credentials = map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test"}
			adapter, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			if err := adapter.Doctor(context.Background(), model); err != nil {
				t.Fatalf("Doctor: %v", err)
			}
			prepared, err := adapter.Prepare(context.Background(), baseRequest())
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			defer prepared.Close()
			sameBinary := prepared.Binary == wantBinary
			if runtime.GOOS == "windows" {
				sameBinary = strings.EqualFold(prepared.Binary, wantBinary)
			}
			if !sameBinary {
				t.Fatalf("prepared binary = %q, want %q", prepared.Binary, wantBinary)
			}
		})
	}
}

func TestPrepareProfileAuthStagesUnderChildHome(t *testing.T) {
	parent := t.TempDir()
	realHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	configSecret := "sk-ant-profile-config-secret"
	credSecret := "sk-ant-profile-creds-secret"
	if err := os.WriteFile(filepath.Join(realHome, ".claude.json"), []byte(`{"oauthAccount":{"accessToken":"`+configSecret+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"`+credSecret+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter, err := New(Options{
		Binary:           dummyExecutable(t),
		Home:             realHome,
		TempParent:       parent,
		SourceEnv:        []string{},
		AllowProfileAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := adapter.Prepare(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	childHome := prepared.Env.Home()
	if childHome == "" || childHome == realHome {
		t.Fatalf("child HOME = %q, want private home", childHome)
	}
	for _, candidate := range []struct {
		rel  string
		want string
	}{
		{".claude.json", "oauthAccount"},
		{filepath.Join(".claude", ".credentials.json"), "claudeAiOauth"},
	} {
		data, err := os.ReadFile(filepath.Join(childHome, candidate.rel))
		if err != nil {
			t.Fatalf("read staged %s under child HOME: %v", candidate.rel, err)
		}
		if !strings.Contains(string(data), candidate.want) {
			t.Errorf("staged %s = %q, want %q", candidate.rel, data, candidate.want)
		}
		if _, err := os.Stat(filepath.Join(prepared.Env.RootPath(), candidate.rel)); err == nil {
			t.Errorf("auth file %s was staged at private root instead of child HOME", candidate.rel)
		}
	}
	redacted := prepared.Redactor().Redact(configSecret + " " + credSecret)
	if strings.Contains(redacted, configSecret) || strings.Contains(redacted, credSecret) {
		t.Fatalf("profile secrets were not registered with the redactor: %q", redacted)
	}
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertDirEmpty(t, parent)
}

func TestExecuteProfileAuthStagesUnderChildHome(t *testing.T) {
	binary := fakeClaudeBinary(t)
	parent := t.TempDir()
	realHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".claude.json"), []byte(`{"oauthAccount":{"accessToken":"sk-ant-profile-config-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".claude", ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"sk-ant-profile-creds-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter, err := New(Options{
		Binary:           binary,
		Home:             realHome,
		TempParent:       parent,
		SourceEnv:        []string{},
		AllowProfileAuth: true,
		ExtraEnv: map[string]string{
			"MINAO_CLAUDE_FAKE": "1",
			"MINAO_CLAUDE_MODE": "profile-auth",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Execute(context.Background(), baseRequest(), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
		t.Fatalf("profile auth result = %+v", result)
	}
	assertDirEmpty(t, parent)
}

func hasAnyPrefix(values []string, prefix string) bool {
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func TestExecuteFakeCLISuccessIsolationAndFlags(t *testing.T) {
	binary := fakeClaudeBinary(t)
	parent := t.TempDir()
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	realHome := t.TempDir()
	if err := os.Mkdir(filepath.Join(realHome, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realHome, ".claude", "settings.json"), []byte(`{"hooks":{"PreToolUse":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sourceEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + realHome,
		"HOST_SECRET=must-not-cross",
		"CLAUDE_CODE_OAUTH_TOKEN=must-not-auto-forward",
	}
	adapter, err := New(Options{
		Binary:     binary,
		Home:       realHome,
		TempParent: parent,
		SourceEnv:  sourceEnv,
		Credentials: map[string]string{
			"ANTHROPIC_API_KEY": "sk-ant-synthetic-secret-12345",
		},
		ExtraEnv: map[string]string{
			"MINAO_CLAUDE_FAKE":    "1",
			"MINAO_CLAUDE_CAPTURE": capturePath,
			"MINAO_CLAUDE_MODE":    "success",
			"MINAO_CLAUDE_RESULT":  "## Summary\nLooks good.\nReview verdict: REQUEST_CHANGES",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	observer := &captureObserver{}
	result, err := adapter.Execute(context.Background(), baseRequest(), observer)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictChangesRequested {
		t.Fatalf("result = %+v", result)
	}
	if !strings.Contains(result.Markdown, "## Summary") {
		t.Fatalf("markdown = %q", result.Markdown)
	}
	assertDirEmpty(t, parent)

	capture := readCapture(t, capturePath)
	args := capture.Args
	for _, want := range []string{
		"-p", "--model", "opus", "--effort", "medium", "--max-turns", "12",
		"--no-session-persistence", "--safe-mode", "--settings", `{"disableAllHooks":true}`,
		"--setting-sources", "user", "--strict-mcp-config",
		"--append-system-prompt", "--tools", "--disallowedTools",
		"--permission-mode", "dontAsk", "--output-format", "json",
	} {
		if !hasArg(args, want) {
			t.Errorf("args missing %s: %v", want, args)
		}
	}
	if hasArg(args, "--allowedTools") {
		t.Errorf("standalone headless mode must not pass an allowlist: %v", args)
	}
	if flag := argValue(t, args, "--tools"); flag != "" {
		t.Errorf("--tools = %q, want empty", flag)
	}
	if hasArg(args, "bypassPermissions") || hasArg(args, "acceptEdits") {
		t.Errorf("unsafe permission mode in args: %v", args)
	}
	systemPrompt := argValue(t, args, "--append-system-prompt")
	if !strings.Contains(systemPrompt, "Focus on concurrency") {
		t.Error("trusted instructions missing from system prompt arg")
	}
	if strings.Contains(systemPrompt, "package main") {
		t.Error("untrusted material leaked into system prompt")
	}
	if !strings.Contains(capture.Stdin, "package main") || !strings.Contains(capture.Stdin, "untrusted_review_material") {
		t.Errorf("stdin missing untrusted material: %q", capture.Stdin)
	}
	if strings.Contains(capture.Stdin, "Focus on concurrency") {
		t.Error("trusted instructions should travel in the system prompt, not mixed into untrusted stdin")
	}
	if capture.Env["HOME"] == realHome || capture.Env["HOME"] == "" {
		t.Fatalf("child HOME was not isolated: %q", capture.Env["HOME"])
	}
	if strings.Contains(capture.Env["HOME"], realHome) {
		t.Fatalf("child HOME points under real home: %q", capture.Env["HOME"])
	}
	if _, ok := capture.Env["HOST_SECRET"]; ok {
		t.Error("unrelated host secret was forwarded to child")
	}
	if _, ok := capture.Env["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		t.Error("unconfigured auth token was auto-forwarded to child")
	}
	if capture.Env["ANTHROPIC_API_KEY"] != "sk-ant-synthetic-secret-12345" {
		t.Error("explicit credential was not forwarded")
	}
	if capture.Cwd == "" || capture.Cwd == "." {
		t.Errorf("unexpected child cwd: %q", capture.Cwd)
	}
	if strings.Contains(observer.String(), "sk-ant-synthetic-secret") || strings.Contains(observer.String(), "Focus on concurrency") || strings.Contains(observer.String(), "package main") {
		t.Errorf("observer leaked secret or prompt material: %v", observer.events)
	}
}

func TestExecuteFakeCLIImageTransport(t *testing.T) {
	binary := fakeClaudeBinary(t)
	parent := t.TempDir()
	capturePath := filepath.Join(t.TempDir(), "capture.json")
	adapter, err := New(Options{
		Binary:     binary,
		TempParent: parent,
		SourceEnv:  []string{"PATH=" + os.Getenv("PATH")},
		ExtraEnv: map[string]string{
			"MINAO_CLAUDE_FAKE":    "1",
			"MINAO_CLAUDE_CAPTURE": capturePath,
			"MINAO_CLAUDE_MODE":    "stream",
			"MINAO_CLAUDE_RESULT":  "Reviewed attachment.\nReview verdict: COMMENT",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	attachment := imageAttachment(t)
	req := baseRequest()
	req.Context.Attachments = []review.Attachment{attachment}
	result, err := adapter.Execute(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Execute image: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
		t.Fatalf("image result = %+v", result)
	}
	capture := readCapture(t, capturePath)
	if !strings.Contains(capture.Stdin, `"image/png"`) || !strings.Contains(capture.Stdin, `"base64"`) {
		t.Fatalf("stdin missing image content block: %q", capture.Stdin)
	}
	if !hasArg(capture.Args, "--input-format") || !hasArg(capture.Args, "--output-format") {
		t.Fatalf("stream formats missing from args: %v", capture.Args)
	}
	assertDirEmpty(t, parent)
}

func TestExecuteRedactionAndFailureClassification(t *testing.T) {
	t.Run("secret redacted from markdown and failures not classified from stderr", func(t *testing.T) {
		binary := fakeClaudeBinary(t)
		capturePath := filepath.Join(t.TempDir(), "capture.json")
		options := Options{
			Binary:      binary,
			TempParent:  t.TempDir(),
			SourceEnv:   []string{"PATH=" + os.Getenv("PATH")},
			Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-secret-leak-98765"},
			ExtraEnv: map[string]string{
				"MINAO_CLAUDE_FAKE":    "1",
				"MINAO_CLAUDE_CAPTURE": capturePath,
				"MINAO_CLAUDE_MODE":    "leak",
			},
		}
		adapter, err := New(options)
		if err != nil {
			t.Fatal(err)
		}
		observer := &captureObserver{}
		result, err := adapter.Execute(context.Background(), baseRequest(), observer)
		if err != nil {
			t.Fatalf("Execute leak: %v", err)
		}
		if strings.Contains(result.Markdown, "sk-ant-secret-leak-98765") {
			t.Fatalf("secret leaked in review markdown: %q", result.Markdown)
		}
		if strings.Contains(observer.String(), "sk-ant-secret-leak-98765") {
			t.Fatalf("secret leaked to observer: %q", observer.String())
		}

		// A plain failure whose stderr mentions 429/auth is not eligible: only
		// the final structured result may classify provider failures.
		capturePath2 := filepath.Join(t.TempDir(), "capture2.json")
		options.ExtraEnv = map[string]string{
			"MINAO_CLAUDE_FAKE":    "1",
			"MINAO_CLAUDE_CAPTURE": capturePath2,
			"MINAO_CLAUDE_MODE":    "fail-plain",
		}
		adapter, err = New(options)
		if err != nil {
			t.Fatal(err)
		}
		result, err = adapter.Execute(context.Background(), baseRequest(), nil)
		if err != nil {
			t.Fatalf("Execute fail-plain: %v", err)
		}
		if result.Status != review.StatusFailed {
			t.Fatalf("plain failure status = %+v", result)
		}
		if strings.Contains(result.Reason, "sk-ant-secret-leak-98765") || strings.Contains(result.Reason, "rate limit") {
			t.Fatalf("plain failure reason must be generic and redacted: %q", result.Reason)
		}
		if IsProviderFailureResult(result) {
			t.Fatalf("stderr must not classify provider failure: %+v", result)
		}
	})

	runMode := func(t *testing.T, mode string) review.ExecutionResult {
		t.Helper()
		adapter, err := New(Options{
			Binary:     fakeClaudeBinary(t),
			TempParent: t.TempDir(),
			SourceEnv:  []string{"PATH=" + os.Getenv("PATH")},
			ExtraEnv: map[string]string{
				"MINAO_CLAUDE_FAKE":    "1",
				"MINAO_CLAUDE_CAPTURE": filepath.Join(t.TempDir(), "capture.json"),
				"MINAO_CLAUDE_MODE":    mode,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := adapter.Execute(context.Background(), baseRequest(), nil)
		if err != nil {
			t.Fatalf("Execute(%s): %v", mode, err)
		}
		return result
	}

	t.Run("quota final result is provider failure", func(t *testing.T) {
		result := runMode(t, "quota")
		if result.Status != review.StatusFailed || !IsProviderFailureResult(result) {
			t.Fatalf("quota result = %+v", result)
		}
		if !strings.HasPrefix(result.Reason, ProviderFailurePrefix) || result.Markdown != "" {
			t.Fatalf("quota reason/markdown = %+v", result)
		}
	})
	t.Run("max turns is not provider failure", func(t *testing.T) {
		result := runMode(t, "maxturns")
		if result.Status != review.StatusFailed || IsProviderFailureResult(result) {
			t.Fatalf("max turns result = %+v", result)
		}
		if !strings.HasPrefix(result.Reason, MaxTurnsReasonPrefix) {
			t.Fatalf("max turns reason = %q", result.Reason)
		}
	})
	t.Run("success mentioning rate limit completes", func(t *testing.T) {
		result := runMode(t, "success-limit")
		if result.Status != review.StatusCompleted || result.Verdict != review.VerdictComment {
			t.Fatalf("success-limit result = %+v", result)
		}
	})
	t.Run("plain text success without structured result never approves", func(t *testing.T) {
		result := runMode(t, "plain-ok")
		if result.Status != review.StatusFailed || result.Verdict != "" {
			t.Fatalf("plain result = %+v", result)
		}
	})
	t.Run("malformed transcript fails closed", func(t *testing.T) {
		result := runMode(t, "bad-json")
		if result.Status != review.StatusFailed || result.Verdict != "" {
			t.Fatalf("bad json result = %+v", result)
		}
	})
}

func TestEmptyReviewOutputIsIncomplete(t *testing.T) {
	t.Run("finalize", func(t *testing.T) {
		adapter, err := New(Options{
			SourceEnv:   []string{},
			Credentials: map[string]string{"ANTHROPIC_API_KEY": "secret-token-value"},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := baseRequest()
		req.Context.Limitations = []string{"context limitation"}
		result, err := adapter.Finalize(context.Background(), FinalizeInput{
			Request: req,
			Stdout:  []byte(`{"type":"result","subtype":"success","is_error":false,"result":" \n\t "}`),
		})
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v, class = %q", err, review.ErrorClassOf(err))
		}
		if result.Status != review.StatusFailed || result.Reason != "claude returned no review output" || result.Verdict != "" {
			t.Fatalf("result = %+v", result)
		}
		if len(result.Limitations) != 1 || result.Limitations[0] != "context limitation" {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})

	t.Run("execute", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake claude wrapper script requires a POSIX shell")
		}
		parent := t.TempDir()
		adapter, err := New(Options{
			Binary:     fakeClaudeBinary(t),
			TempParent: parent,
			SourceEnv:  []string{"PATH=" + os.Getenv("PATH")},
			ExtraEnv: map[string]string{
				"MINAO_CLAUDE_FAKE": "1",
				"MINAO_CLAUDE_MODE": "empty",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := adapter.Execute(context.Background(), baseRequest(), nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v, class = %q", err, review.ErrorClassOf(err))
		}
		if result.Status != review.StatusFailed || result.Reason != "claude returned no review output" || result.Verdict != "" {
			t.Fatalf("result = %+v", result)
		}
		assertDirEmpty(t, parent)
	})
}

func TestExecuteHonorsCancellationAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake claude wrapper script requires a POSIX shell")
	}
	binary := fakeClaudeBinary(t)
	parent := t.TempDir()
	adapter, err := New(Options{
		Binary:     binary,
		TempParent: parent,
		SourceEnv:  []string{"PATH=" + os.Getenv("PATH")},
		ExtraEnv: map[string]string{
			"MINAO_CLAUDE_FAKE":    "1",
			"MINAO_CLAUDE_CAPTURE": filepath.Join(t.TempDir(), "capture.json"),
			"MINAO_CLAUDE_MODE":    "sleep",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result, err := adapter.Execute(ctx, baseRequest(), nil)
	if err == nil {
		t.Fatalf("Execute sleep returned nil error, result = %+v", result)
	}
	if review.ErrorClassOf(err) != review.ClassTimeout {
		t.Fatalf("error = %v, class = %s", err, review.ErrorClassOf(err))
	}
	if result.Status != review.StatusFailed {
		t.Fatalf("canceled result = %+v", result)
	}
	assertDirEmpty(t, parent)
}

func TestFinalizeActionExecutionFileBridge(t *testing.T) {
	adapter, err := New(Options{SourceEnv: []string{}, Credentials: map[string]string{"ANTHROPIC_API_KEY": "secret-token-value"}, MaxOutputBytes: 64 * 1024})
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "execution.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	approve := writeFile(t, `[
		{"type":"user","message":"tool result: 401 unauthorized rate limit"},
		{"type":"result","subtype":"success","is_error":false,"result":"## Review\n\n~~~minao-review\n{\"version\":1,\"verdict\":\"pass\",\"summary\":\"Clean.\",\"findings\":[],\"limitations\":[]}\n~~~\n"}
	]`)
	result, err := adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: approve})
	if err != nil {
		t.Fatalf("Finalize approve: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass || len(result.Limitations) != 0 {
		t.Fatalf("approve result = %+v", result)
	}
	legacyApprove := writeFile(t, `{"type":"result","subtype":"success","is_error":false,"result":"## Review\nClean.\nReview verdict: APPROVE"}`)
	legacy, err := adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: legacyApprove})
	if err != nil {
		t.Fatalf("Finalize legacy approve: %v", err)
	}
	if legacy.Status != review.StatusCompleted || legacy.Verdict != review.VerdictComment || len(legacy.Limitations) == 0 {
		t.Fatalf("legacy prose must not approve: %+v", legacy)
	}

	req := baseRequest()
	req.Context.Limitations = []string{"skipped symlink outside scope", "secret-token-value leaked"}
	result, err = adapter.Finalize(context.Background(), FinalizeInput{Request: req, ExecutionFile: approve})
	if err != nil {
		t.Fatalf("Finalize with limitations: %v", err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("limitations must downgrade pass to comment: %+v", result)
	}
	if len(result.Limitations) < 2 || strings.Contains(strings.Join(result.Limitations, " "), "secret-token-value") {
		t.Fatalf("limitations not preserved/redacted: %v", result.Limitations)
	}
	aggregate := review.ReviewResult{
		Status:      result.Status,
		Verdict:     result.Verdict,
		Findings:    result.Findings,
		Limitations: result.Limitations,
		Attempts:    []review.Attempt{{Status: review.StatusCompleted, Verdict: result.Verdict}},
	}
	if aggregate.Approved() {
		t.Fatal("incomplete review must not approve")
	}

	missingVerdict := writeFile(t, `{"type":"result","subtype":"success","is_error":false,"result":"No verdict here."}`)
	result, err = adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: missingVerdict})
	if err != nil {
		t.Fatalf("Finalize missing verdict: %v", err)
	}
	if result.Verdict != review.VerdictComment || len(result.Limitations) == 0 {
		t.Fatalf("missing verdict result = %+v", result)
	}

	maxTurns := writeFile(t, `[
		{"type":"user","message":"tool result: HTTP 401 unauthorized"},
		{"type":"result","subtype":"error_max_turns","is_error":true,"result":""}
	]`)
	result, err = adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: maxTurns, ExitCode: 1})
	if err != nil {
		t.Fatalf("Finalize max turns: %v", err)
	}
	if result.Status != review.StatusFailed || IsProviderFailureResult(result) || !strings.HasPrefix(result.Reason, MaxTurnsReasonPrefix) {
		t.Fatalf("max turns action result = %+v", result)
	}

	quota := writeFile(t, `[{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 429 rate limit exceeded"}]`)
	result, err = adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: quota, ExitCode: 1})
	if err != nil {
		t.Fatalf("Finalize quota: %v", err)
	}
	if result.Status != review.StatusFailed || !IsProviderFailureResult(result) {
		t.Fatalf("quota action result = %+v", result)
	}

	if _, err := adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: filepath.Join(t.TempDir(), "missing.json")}); err == nil {
		t.Fatal("missing execution file must error")
	}

	small, err := New(Options{SourceEnv: []string{}, MaxOutputBytes: 16})
	if err != nil {
		t.Fatal(err)
	}
	large := writeFile(t, strings.Repeat("x", 64))
	result, err = small.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: large})
	if err == nil || result.Status != review.StatusFailed {
		t.Fatalf("oversized execution file result = %+v, err = %v", result, err)
	}
	result, err = small.Finalize(context.Background(), FinalizeInput{
		Request:         baseRequest(),
		Stdout:          []byte(`{"type":"result","subtype":"success","is_error":false,"result":"Review verdict: APPROVE"}`),
		StdoutTruncated: true,
	})
	if err == nil || result.Status != review.StatusFailed {
		t.Fatalf("truncated stdout result = %+v, err = %v", result, err)
	}
}

func TestPinnedCliFlagsAgainstOfficialHelp(t *testing.T) {
	claudePath, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude CLI not installed; official help flag check skipped")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, claudePath, "--help")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("claude --help failed: %v\n%s", err, out)
	}
	help := string(out)
	for _, flag := range []string{
		"--print",
		"--model",
		"--effort",
		"--max-turns",
		"--no-session-persistence",
		"--safe-mode",
		"--settings",
		"--setting-sources",
		"--strict-mcp-config",
		"--append-system-prompt",
		"--tools",
		"--allowedTools",
		"--disallowedTools",
		"--permission-mode",
		"--output-format",
		"--input-format",
	} {
		if strings.Contains(help, flag) {
			continue
		}
		if flag == "--max-turns" {
			// The pinned registry/workflow contract keeps --max-turns; newer
			// help output may omit it while the CLI still accepts it.
			okCmd := exec.CommandContext(ctx, claudePath, "--max-turns", "1", "--version")
			if err := okCmd.Run(); err == nil {
				continue
			}
		}
		t.Errorf("official claude --help no longer lists pinned flag %s", flag)
	}
	for _, value := range []string{"dontAsk", "stream-json", "json"} {
		if !strings.Contains(help, value) {
			t.Errorf("official claude --help no longer documents value %q", value)
		}
	}
}

type captureObserver struct {
	events []review.Progress
}

func (o *captureObserver) Observe(progress review.Progress) {
	o.events = append(o.events, progress)
}

func (o *captureObserver) String() string {
	data, _ := json.Marshal(o.events)
	return string(data)
}

type fakeCapture struct {
	Args  []string          `json:"args"`
	Stdin string            `json:"stdin"`
	Cwd   string            `json:"cwd"`
	Env   map[string]string `json:"env"`
}

func readCapture(t *testing.T, path string) fakeCapture {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	var capture fakeCapture
	if err := json.Unmarshal(data, &capture); err != nil {
		t.Fatalf("decode capture: %v", err)
	}
	return capture
}

func TestExplicitlyEmptySourceEnvIgnoresHostEnvironment(t *testing.T) {
	hostSecrets := map[string]string{
		"ANTHROPIC_API_KEY":               "host-claude-api-secret",
		"CLAUDE_CODE_OAUTH_TOKEN":         "host-claude-oauth-secret",
		"MINAO_CLAUDE_TEST_FORWARD_VALUE": "host-claude-forward-secret",
	}
	for name, value := range hostSecrets {
		t.Setenv(name, value)
	}
	adapter, err := New(Options{
		Binary:     dummyExecutable(t),
		Home:       t.TempDir(),
		TempParent: t.TempDir(),
		SourceEnv:  []string{},
		ForwardEnv: []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN", "MINAO_CLAUDE_TEST_FORWARD_VALUE"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if source := adapter.sourceEnv(); source == nil || len(source) != 0 {
		t.Fatalf("sourceEnv() = %#v, want non-nil empty slice", source)
	}
	prepared, err := adapter.Prepare(context.Background(), baseRequest())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	childEnv := prepared.Env.Env()
	for name, value := range hostSecrets {
		if got, ok := prepared.Env.Lookup(name); ok && got != "" {
			t.Errorf("child environment forwarded host %s = %q", name, got)
		}
		for _, entry := range childEnv {
			if strings.Contains(entry, value) {
				t.Errorf("child environment leaked host credential via %q", entry)
			}
		}
	}
}

func TestNewRejectsInvalidShellPermissionsLocal(t *testing.T) {
	_, err := New(Options{
		Binary:               dummyExecutable(t),
		TempParent:           t.TempDir(),
		ShellMode:            "read-only",
		AllowedShellCommands: []string{"go test *"},
	})
	if err == nil {
		t.Fatal("New accepted shell commands outside allowlist mode")
	}
	if review.ErrorClassOf(err) != review.ClassInvalidRequest {
		t.Fatalf("error class = %q, err = %v", review.ErrorClassOf(err), err)
	}
	if !strings.Contains(err.Error(), `permissions.allowedCommands requires shell "allowlist"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestPrepareNativeReviewShellModesLocal(t *testing.T) {
	prepareNative := func(t *testing.T, opts Options) *PreparedExecution {
		t.Helper()
		workspace := t.TempDir()
		if err := os.Mkdir(filepath.Join(workspace, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		opts.Binary = dummyExecutable(t)
		opts.TempParent = t.TempDir()
		adapter, err := New(opts)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		req := baseRequest()
		req.Context.Git = &review.GitScope{
			BaseSHA:   strings.Repeat("1", 40),
			MergeBase: strings.Repeat("2", 40),
			HeadSHA:   strings.Repeat("3", 40),
		}
		req.Context.Workspace = workspace
		prepared, err := adapter.Prepare(context.Background(), req)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		return prepared
	}

	t.Run("default and read-only identical", func(t *testing.T) {
		defaultPrepared := prepareNative(t, Options{})
		defer defaultPrepared.Close()
		readOnlyPrepared := prepareNative(t, Options{ShellMode: "read-only"})
		defer readOnlyPrepared.Close()
		if got, want := flagValues(defaultPrepared.Args, "--allowedTools"), flagValues(readOnlyPrepared.Args, "--allowedTools"); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("read-only allowedTools = %v, want %v", want, got)
		}
		defaultDenied := flagValues(defaultPrepared.Args, "--disallowedTools")
		readOnlyDenied := flagValues(readOnlyPrepared.Args, "--disallowedTools")
		if strings.Join(defaultDenied, ",") != strings.Join(readOnlyDenied, ",") {
			t.Fatalf("read-only disallowedTools = %v, want %v", readOnlyDenied, defaultDenied)
		}
		for _, want := range []string{
			"ScheduleWakeup", "WebFetch", "WebSearch",
			"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)",
		} {
			if !hasArg(readOnlyDenied, want) {
				t.Errorf("read-only disallowedTools missing %q: %v", want, readOnlyDenied)
			}
		}
	})

	t.Run("allowlist formats Bash rules", func(t *testing.T) {
		prepared := prepareNative(t, Options{
			ShellMode:            "allowlist",
			AllowedShellCommands: []string{"go test   *", "npm run lint"},
		})
		defer prepared.Close()
		allowed := flagValues(prepared.Args, "--allowedTools")
		for _, want := range []string{
			"Read", "Grep", "Glob", "Bash(git blame:*)", "Bash(git status:*)",
			"Bash(go test:*)", "Bash(npm run lint)",
		} {
			if !hasArg(allowed, want) {
				t.Errorf("allowlist allowedTools missing %q: %v", want, allowed)
			}
		}
		if hasArg(allowed, "Bash") {
			t.Errorf("allowlist must not allow bare Bash: %v", allowed)
		}
		denied := flagValues(prepared.Args, "--disallowedTools")
		for _, want := range []string{
			"ScheduleWakeup", "WebFetch", "WebSearch",
			"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)",
		} {
			if !hasArg(denied, want) {
				t.Errorf("allowlist disallowedTools missing %q: %v", want, denied)
			}
		}
	})

	t.Run("full allows Bash and lifts git read denies", func(t *testing.T) {
		prepared := prepareNative(t, Options{ShellMode: "full"})
		defer prepared.Close()
		allowed := flagValues(prepared.Args, "--allowedTools")
		if !hasArg(allowed, "Bash") {
			t.Fatalf("full allowedTools missing Bash: %v", allowed)
		}
		denied := flagValues(prepared.Args, "--disallowedTools")
		for _, forbidden := range []string{"Bash(git diff:*)", "Bash(git log:*)", "Bash(git show:*)"} {
			if hasArg(denied, forbidden) {
				t.Errorf("full disallowedTools must not include %q: %v", forbidden, denied)
			}
		}
		for _, want := range []string{"ScheduleWakeup", "WebFetch", "WebSearch"} {
			if !hasArg(denied, want) {
				t.Errorf("full disallowedTools missing %q: %v", want, denied)
			}
		}
	})

	t.Run("standalone material stays locked down with full mode", func(t *testing.T) {
		opts := Options{
			Binary:     dummyExecutable(t),
			TempParent: t.TempDir(),
			ShellMode:  "full",
		}
		adapter, err := New(opts)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		prepared, err := adapter.Prepare(context.Background(), baseRequest())
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		defer prepared.Close()
		if prepared.Mode != ModeHeadlessPrompt {
			t.Fatalf("mode = %s, want headless_prompt", prepared.Mode)
		}
		if hasArg(prepared.Args, "--allowedTools") {
			t.Errorf("standalone full mode must not expose allowedTools: %v", prepared.Args)
		}
		if flag := argValue(t, prepared.Args, "--tools"); flag != "" {
			t.Errorf("--tools = %q, want empty", flag)
		}
		denied := flagValues(prepared.Args, "--disallowedTools")
		for _, want := range []string{"ScheduleWakeup", "WebFetch", "WebSearch", "Bash"} {
			if !hasArg(denied, want) {
				t.Errorf("standalone disallowedTools missing %q: %v", want, denied)
			}
		}
	})
}

func TestFinalizeStructuredPreviousFindingsCanonicalAndDowngrade(t *testing.T) {
	adapter, err := New(Options{SourceEnv: []string{}, Credentials: map[string]string{"ANTHROPIC_API_KEY": "secret-token-value"}})
	if err != nil {
		t.Fatal(err)
	}
	content := `{"type":"result","subtype":"success","is_error":false,"result":"~~~minao-review\n{\"version\":1,\"verdict\":\"pass\",\"summary\":\"Looks fine.\",\"previous_findings\":[{\"severity\":\"high\",\"location\":{\"path\":\"old/widget.go\",\"start_line\":10},\"description\":\"Old issue.\",\"status\":\"not_addressed\",\"evidence\":\"Still present.\"}]}\n~~~"}`
	path := filepath.Join(t.TempDir(), "execution.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := adapter.Finalize(context.Background(), FinalizeInput{Request: baseRequest(), ExecutionFile: path})
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if len(result.PreviousFindings) != 1 || result.PreviousFindings[0].Status != review.PreviousFindingNotAddressed {
		t.Fatalf("previous findings = %+v", result.PreviousFindings)
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") ||
		!strings.Contains(result.Markdown, "## Previous Findings") ||
		!strings.Contains(result.Markdown, "**Status:** Not addressed") {
		t.Fatalf("Markdown = %q", result.Markdown)
	}
}
