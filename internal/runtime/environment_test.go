package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	fileName := name
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		fileName = name + ".EXE"
	}
	path := filepath.Join(dir, fileName)
	mode := os.FileMode(0o755)
	if runtime.GOOS == "windows" {
		mode = 0o644
	}
	if err := os.WriteFile(path, []byte("fake executable\n"), mode); err != nil {
		t.Fatalf("write executable: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod executable: %v", err)
		}
	}
	return path
}

func samePath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func TestBuildEnvironmentIsolatesProfileAndOptInCredentials(t *testing.T) {
	sourceHome := filepath.Join(t.TempDir(), "runner-home")
	if err := os.MkdirAll(sourceHome, 0o755); err != nil {
		t.Fatal(err)
	}
	toolDir := filepath.Join(t.TempDir(), "tool dir with spaces")
	var sourcePath string
	if runtime.GOOS == "windows" {
		sourcePath = strings.Join([]string{toolDir, `C:\Windows\System32`}, string(os.PathListSeparator))
	} else {
		sourcePath = strings.Join([]string{toolDir, "/mnt/c/Windows", "/usr/bin"}, string(os.PathListSeparator))
	}
	source := []string{
		"HOME=" + sourceHome,
		"XDG_CONFIG_HOME=" + filepath.Join(sourceHome, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(sourceHome, ".local", "share"),
		"GIT_CONFIG_SYSTEM=/etc/gitconfig-host",
		"PATH=" + sourcePath,
		"OPENCODE_CONFIG=" + filepath.Join(sourceHome, ".config", "opencode", "opencode.json"),
		"OPENCODE_CONFIG_DIR=" + filepath.Join(sourceHome, ".config", "opencode"),
		"DEEPSEEK_API_KEY=sk-source-secret-123456",
		"AWS_SECRET_ACCESS_KEY=aws-secret-value",
		"LANG=C.UTF-8",
		"TERM=xterm",
	}
	env, err := BuildEnvironment(EnvironmentOptions{
		TempParent: t.TempDir(),
		Home:       sourceHome,
		Source:     source,
		ToolDirs:   []string{toolDir},
		Credentials: map[string]string{
			"DEEPSEEK_API_KEY": "sk-repo-secret-key",
		},
	})
	if err != nil {
		t.Fatalf("BuildEnvironment: %v", err)
	}
	rootPath := env.RootPath()
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = env.Close()
		}
	})

	if !env.Isolated() {
		t.Fatal("default environment must be isolated")
	}
	if env.Root() == nil || rootPath == "" {
		t.Fatal("private root missing")
	}
	if info, err := os.Stat(rootPath); err != nil || !info.IsDir() {
		t.Fatalf("root stat: %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("root mode = %o, want 700", info.Mode().Perm())
	}

	home, ok := env.Lookup("HOME")
	if !ok || samePath(home, sourceHome) || !strings.HasPrefix(filepath.Clean(home), filepath.Clean(rootPath)) {
		t.Fatalf("HOME = %q (source %q, root %q)", home, sourceHome, rootPath)
	}
	if env.Home() != home {
		t.Fatalf("Environment.Home() = %q, want %q", env.Home(), home)
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "GIT_CONFIG_GLOBAL", "GH_CONFIG_DIR", "TMPDIR", "TEMP", "TMP"} {
		value, ok := env.Lookup(key)
		if !ok || !strings.HasPrefix(filepath.Clean(value), filepath.Clean(rootPath)) {
			t.Fatalf("%s = %q, want under private root %q", key, value, rootPath)
		}
	}
	for _, key := range []string{"OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR", "AWS_SECRET_ACCESS_KEY", "TERM"} {
		if value, ok := env.Lookup(key); ok {
			t.Fatalf("%s must not be inherited, got %q", key, value)
		}
	}
	if value, ok := env.Lookup("GIT_CONFIG_SYSTEM"); !ok || value != os.DevNull {
		t.Fatalf("GIT_CONFIG_SYSTEM = %q (%v), want %q", value, ok, os.DevNull)
	}
	if value, ok := env.Lookup("DEEPSEEK_API_KEY"); !ok || value != "sk-repo-secret-key" {
		t.Fatalf("opt-in credential missing or wrong: %q (%v)", value, ok)
	}
	if value, ok := env.Lookup("LANG"); !ok || value != "C.UTF-8" {
		t.Fatalf("LANG = %q (%v)", value, ok)
	}

	pathValue, _ := env.Lookup("PATH")
	pathDirs := SplitPathList(pathValue)
	if len(pathDirs) == 0 || !samePath(pathDirs[0], toolDir) {
		t.Fatalf("PATH first entry = %v, want %q", pathDirs, toolDir)
	}
	if len(pathDirs) > 1 && !samePath(pathDirs[1], env.BinDir()) {
		t.Fatalf("PATH second entry = %q, want private bin dir %q", pathDirs[1], env.BinDir())
	}
	if runtime.GOOS != "windows" && strings.Contains(pathValue, "/mnt/c/Windows") {
		t.Fatalf("WSL interop path leaked into PATH: %q", pathValue)
	}

	authPath, err := env.WritePrivateFile("home/.local/share/opencode/auth.json", []byte(`{"deepseek":{"type":"api","key":"sk-repo-secret-key"}}`), 0o600)
	if err != nil {
		t.Fatalf("WritePrivateFile: %v", err)
	}
	if !strings.HasPrefix(filepath.Clean(authPath), filepath.Clean(rootPath)) {
		t.Fatalf("auth path outside root: %q", authPath)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(authPath); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("auth mode = %o, want 600", info.Mode().Perm())
		}
	}
	masked := env.Redactor().Redact("failed with sk-repo-secret-key and Bearer abcdef123456")
	if strings.Contains(masked, "sk-repo-secret-key") || strings.Contains(masked, "abcdef123456") {
		t.Fatalf("redactor leaked credential: %q", masked)
	}

	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	if _, err := os.Stat(rootPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root still exists after Close: %v", err)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestEnvironmentForwardOptInExtraAndRemove(t *testing.T) {
	source := []string{
		"PATH=/usr/bin",
		"DEEPSEEK_API_KEY=sk-forward-secret-123",
		"OPENCODE_API_KEY=",
		"UNRELATED=not-forwarded",
		"REMOVED=gone",
		"LANG=xx_YY",
	}
	env, err := BuildEnvironment(EnvironmentOptions{
		TempParent: t.TempDir(),
		Source:     source,
		Forward:    []string{"DEEPSEEK_API_KEY", "UNRELATED", "OPENCODE_API_KEY"},
		Credentials: map[string]string{
			"CUSTOM_TOKEN":   "custom-secret-999",
			"EMPTY_CRED":     "",
			"ANOTHER_SECRET": "another-secret-888",
		},
		Extra: map[string]string{
			"OPENCODE_CONFIG": "/must/be/removed",
			"SAFE_NOTE":       "ok",
			"EXTRA_API_KEY":   "extra-secret-777",
		},
		Remove: []string{"LANG", "ANOTHER_SECRET"},
	})
	if err != nil {
		t.Fatalf("BuildEnvironment: %v", err)
	}
	defer env.Close()

	if value, ok := env.Lookup("DEEPSEEK_API_KEY"); !ok || value != "sk-forward-secret-123" {
		t.Fatalf("forwarded credential = %q (%v)", value, ok)
	}
	if value, ok := env.Lookup("UNRELATED"); !ok || value != "not-forwarded" {
		t.Fatalf("explicitly forwarded variable = %q (%v)", value, ok)
	}
	if _, ok := env.Lookup("OPENCODE_API_KEY"); ok {
		t.Fatal("empty forwarded variable must not be set")
	}
	if value, ok := env.Lookup("CUSTOM_TOKEN"); !ok || value != "custom-secret-999" {
		t.Fatalf("explicit credential = %q (%v)", value, ok)
	}
	if _, ok := env.Lookup("EMPTY_CRED"); ok {
		t.Fatal("empty explicit credential must be unset")
	}
	if _, ok := env.Lookup("ANOTHER_SECRET"); ok {
		t.Fatal("removed variable must be absent")
	}
	if _, ok := env.Lookup("LANG"); ok {
		t.Fatal("removed baseline variable must be absent")
	}
	if _, ok := env.Lookup("OPENCODE_CONFIG"); ok {
		t.Fatal("OPENCODE_CONFIG must always be stripped")
	}
	if value, ok := env.Lookup("SAFE_NOTE"); !ok || value != "ok" {
		t.Fatalf("EXTRA value = %q (%v)", value, ok)
	}
	if value, ok := env.Lookup("EXTRA_API_KEY"); !ok || value != "extra-secret-777" {
		t.Fatalf("EXTRA_API_KEY = %q (%v)", value, ok)
	}

	redactor := env.Redactor()
	masked := redactor.Redact("sk-forward-secret-123 custom-secret-999 extra-secret-777 another-secret-888")
	for _, secret := range []string{"sk-forward-secret-123", "custom-secret-999", "extra-secret-777", "another-secret-888"} {
		if strings.Contains(masked, secret) {
			t.Fatalf("redactor leaked %q in %q", secret, masked)
		}
	}
}

func TestBuildEnvironmentFailureCleansPrivateRoot(t *testing.T) {
	parent := t.TempDir()
	_, err := BuildEnvironment(EnvironmentOptions{
		TempParent: parent,
		Source:     []string{"PATH=/usr/bin"},
		Extra:      map[string]string{"BAD=NAME": "value"},
	})
	if err == nil {
		t.Fatal("expected invalid env name error")
	}
	entries, readErr := os.ReadDir(parent)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("partial private root left behind: %v", entries)
	}

	parent = t.TempDir()
	_, err = BuildEnvironment(EnvironmentOptions{
		TempParent: parent,
		Source:     []string{"PATH=/usr/bin"},
		Credentials: map[string]string{
			"BAD\000NAME": "value",
		},
	})
	if err == nil {
		t.Fatal("expected invalid credential name error")
	}
	entries, readErr = os.ReadDir(parent)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("partial private root left behind after credential error: %v", entries)
	}
}

func TestEnvironmentPreserveProfileKeepsNativeConfigButNotSecrets(t *testing.T) {
	sourceHome := filepath.Join(t.TempDir(), "native-home")
	sourceConfig := filepath.Join(sourceHome, ".config")
	sourceGH := filepath.Join(sourceConfig, "gh")
	sourceGit := filepath.Join(sourceHome, ".gitconfig")
	sourceGitSystem := filepath.Join(sourceHome, ".gitconfig-system")
	source := []string{
		"HOME=" + sourceHome,
		"XDG_CONFIG_HOME=" + sourceConfig,
		"XDG_DATA_HOME=" + filepath.Join(sourceHome, ".local", "share"),
		"GH_CONFIG_DIR=" + sourceGH,
		"GIT_CONFIG_GLOBAL=" + sourceGit,
		"GIT_CONFIG_SYSTEM=" + sourceGitSystem,
		"PATH=/usr/bin",
		"DEEPSEEK_API_KEY=sk-native-secret-123",
		"AWS_SECRET_ACCESS_KEY=aws-native-secret",
	}
	env, err := BuildEnvironment(EnvironmentOptions{
		TempParent:      t.TempDir(),
		PreserveProfile: true,
		Home:            sourceHome,
		Source:          source,
	})
	if err != nil {
		t.Fatalf("BuildEnvironment: %v", err)
	}
	defer env.Close()
	if env.Isolated() {
		t.Fatal("PreserveProfile environment must report non-isolated")
	}
	checks := map[string]string{
		"HOME":              sourceHome,
		"XDG_CONFIG_HOME":   sourceConfig,
		"XDG_DATA_HOME":     filepath.Join(sourceHome, ".local", "share"),
		"GH_CONFIG_DIR":     sourceGH,
		"GIT_CONFIG_GLOBAL": sourceGit,
		"GIT_CONFIG_SYSTEM": sourceGitSystem,
	}
	for key, want := range checks {
		got, ok := env.Lookup(key)
		if !ok || !samePath(got, want) {
			t.Fatalf("%s = %q (%v), want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"DEEPSEEK_API_KEY", "AWS_SECRET_ACCESS_KEY"} {
		if value, ok := env.Lookup(key); ok {
			t.Fatalf("%s must not be inherited: %q", key, value)
		}
	}
	tmp, _ := env.Lookup("TMPDIR")
	if !strings.HasPrefix(filepath.Clean(tmp), filepath.Clean(env.RootPath())) {
		t.Fatalf("TMPDIR = %q, want private temp under %q", tmp, env.RootPath())
	}
}

func TestTempRootPermissionsAndTraversal(t *testing.T) {
	parent := t.TempDir()
	root, err := NewTempRoot(parent)
	if err != nil {
		t.Fatalf("NewTempRoot: %v", err)
	}
	rootPath := root.Path()
	if runtime.GOOS != "windows" {
		info, err := os.Stat(rootPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Fatalf("root mode = %o, want 700", info.Mode().Perm())
		}
	}
	for _, bad := range []string{"../escape", "/absolute", filepath.Join("a", "..", "..", "escape")} {
		if _, err := root.WriteFile(bad, []byte("x"), 0o600); err == nil {
			t.Fatalf("WriteFile(%q) succeeded, want traversal error", bad)
		}
		if _, err := root.Dir(bad); err == nil {
			t.Fatalf("Dir(%q) succeeded, want traversal error", bad)
		}
	}
	path, err := root.WriteFile("nested/file.txt", []byte("data"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "data" {
		t.Fatalf("read staged file: %q, %v", data, err)
	}
	if err := root.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(rootPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("root still exists: %v", err)
	}
	if _, err := root.Dir("after"); err == nil {
		t.Fatal("Dir after Cleanup must fail")
	}
	if root.Path() != rootPath {
		t.Fatalf("Path changed after Cleanup: %q", root.Path())
	}
	if err := root.Cleanup(); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}
}

func TestRedactorMasksSecretsAndTokens(t *testing.T) {
	r := NewRedactor("super-secret-value", "abc")
	r.AddSecrets("another-literal-secret")
	input := strings.Join([]string{
		"sk-abcdefgh123456",
		"AIzaABCDEFGHIJKLMNOP",
		"ghp_1234567890abcdef",
		"Bearer abc.def-ghi",
		`{"apiKey":"manifest-secret"}`,
		"Authorization: Bearer rawtoken123",
		"password=hunter2",
		"maxTokens: 4096",
		"super-secret-value",
		"another-literal-secret",
		"abc should remain",
	}, " | ")
	masked := r.Redact(input)
	for _, leaked := range []string{
		"sk-abcdefgh123456",
		"AIzaABCDEFGHIJKLMNOP",
		"ghp_1234567890abcdef",
		"abc.def-ghi",
		"manifest-secret",
		"rawtoken123",
		"hunter2",
		"super-secret-value",
		"another-literal-secret",
	} {
		if strings.Contains(masked, leaked) {
			t.Fatalf("redactor leaked %q in %q", leaked, masked)
		}
	}
	if !strings.Contains(masked, "maxTokens: 4096") {
		t.Fatalf("non-secret token-like field was redacted: %q", masked)
	}
	if !strings.Contains(masked, "abc should remain") {
		t.Fatalf("short literal should be ignored: %q", masked)
	}
	if !strings.Contains(masked, "Bearer <redacted>") && !strings.Contains(masked, "<redacted>") {
		t.Fatalf("expected masked marker in %q", masked)
	}
	if got := string(r.RedactBytes([]byte("sk-abcdefgh123456"))); strings.Contains(got, "sk-abcdefgh") {
		t.Fatalf("RedactBytes leaked: %q", got)
	}
	if got := NewRedactor().Redact("nothing secret"); got != "nothing secret" {
		t.Fatalf("unexpected change: %q", got)
	}
}

func TestDiscoveryUserToolPrecedenceWSLAndSpaces(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	spaceDir := filepath.Join(root, "bin with space")
	otherDir := filepath.Join(root, "other-bin")
	toolPath := writeTestExecutable(t, spaceDir, "tool")
	writeTestExecutable(t, otherDir, "tool")
	pathEnv := strings.Join([]string{spaceDir, otherDir}, string(os.PathListSeparator))

	got, err := ResolveNativeBinary("tool", pathEnv)
	if err != nil {
		t.Fatalf("ResolveNativeBinary: %v", err)
	}
	if !samePath(got, toolPath) {
		t.Fatalf("resolved = %q, want %q", got, toolPath)
	}

	// Directories are not executables; missing names report ErrNotFound.
	if err := os.Mkdir(filepath.Join(otherDir, "notafile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveNativeBinary("notafile", pathEnv); !errors.Is(err, ErrNotFound) {
		t.Fatalf("directory resolution err = %v, want ErrNotFound", err)
	}
	if _, err := ResolveNativeBinary("missing-tool", pathEnv); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing resolution err = %v, want ErrNotFound", err)
	}

	// Native profile tool directories take precedence over PATH, with
	// ~/.opencode/bin ahead of ~/.local/bin.
	if err := os.MkdirAll(filepath.Join(home, ".local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	localTool := writeTestExecutable(t, filepath.Join(home, ".local", "bin"), "homeonly")
	homeGot, err := ResolveBinary(home, pathEnv, "homeonly")
	if err != nil {
		t.Fatalf("ResolveBinary home tool: %v", err)
	}
	if !samePath(homeGot, localTool) {
		t.Fatalf("home tool = %q, want %q", homeGot, localTool)
	}
	// ResolveNativeBinary must not implicitly consult profile directories.
	if _, err := ResolveNativeBinary("homeonly", pathEnv); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveNativeBinary found profile tool: %v", err)
	}

	precedencePath := writeTestExecutable(t, filepath.Join(home, ".opencode", "bin"), "both")
	localPrecedence := writeTestExecutable(t, filepath.Join(home, ".local", "bin"), "both")
	_ = localPrecedence
	pathPrecedence := writeTestExecutable(t, otherDir, "both")
	_ = pathPrecedence
	bothGot, err := ResolveBinary(home, pathEnv, "both")
	if err != nil {
		t.Fatalf("ResolveBinary precedence: %v", err)
	}
	if !samePath(bothGot, precedencePath) {
		t.Fatalf("precedence path = %q, want %q", bothGot, precedencePath)
	}
	// Fallbacks are tried in order when the primary is missing.
	fallbackGot, err := ResolveBinary(home, pathEnv, "missing-primary", "homeonly")
	if err != nil || !samePath(fallbackGot, localTool) {
		t.Fatalf("fallback = %q, %v", fallbackGot, err)
	}

	wslCases := map[string]bool{
		"/mnt/c":         true,
		"/mnt/c/Windows": true,
		"/mnt/Z/tools":   true,
		"/mnt/cd/tools":  false,
		"/mnt/1/tools":   false,
		"/usr/bin":       false,
		"relative/path":  false,
	}
	for dir, want := range wslCases {
		if got := IsWSLInteropDir(dir); got != want {
			t.Fatalf("IsWSLInteropDir(%q) = %v, want %v", dir, got, want)
		}
	}
	filtered := FilterNativeDirs([]string{"/mnt/c/Windows", "/usr/bin", "", "/mnt/C", spaceDir})
	if len(filtered) != 2 || filtered[0] != "/usr/bin" || filtered[1] != spaceDir {
		t.Fatalf("FilterNativeDirs = %v", filtered)
	}
	searchDirs := DefaultSearchDirs(home, pathEnv)
	if len(searchDirs) < 4 || !samePath(searchDirs[0], filepath.Join(home, ".opencode", "bin")) ||
		!samePath(searchDirs[1], filepath.Join(home, ".local", "bin")) || !samePath(searchDirs[2], spaceDir) {
		t.Fatalf("DefaultSearchDirs = %v", searchDirs)
	}
	tools := DiscoverTools(home, pathEnv, []string{"tool", "missing-tool"})
	if len(tools) != 2 || !tools[0].Found || !samePath(tools[0].Path, toolPath) || tools[1].Found {
		t.Fatalf("DiscoverTools = %+v", tools)
	}
}

func TestPlatformExecutableNames(t *testing.T) {
	if got := candidateExecutableNames("tool", "linux", ".EXE"); len(got) != 1 || got[0] != "tool" {
		t.Fatalf("linux names = %v", got)
	}
	got := candidateExecutableNames("tool", "windows", ".EXE;.CMD")
	if len(got) != 2 || got[0] != "tool.EXE" || got[1] != "tool.CMD" {
		t.Fatalf("windows names = %v", got)
	}
	if got := candidateExecutableNames("tool.exe", "windows", ".EXE;.CMD"); len(got) != 1 || got[0] != "tool.exe" {
		t.Fatalf("windows explicit ext names = %v", got)
	}
}

func TestDiscoveryAuthAndProfilesStaySeparate(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	authFile := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if err := os.MkdirAll(filepath.Dir(authFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authFile, []byte(`{"deepseek":{"type":"api","key":"sk-profile-secret"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	envNames := DiscoverAuthEnv([]string{
		"DEEPSEEK_API_KEY=sk-env-secret-123",
		"OPENCODE_API_KEY=",
		"GH_TOKEN=ghp_token1234567890",
	}, []string{"DEEPSEEK_API_KEY", "OPENCODE_API_KEY", "GH_TOKEN", "MISSING_KEY"})
	if strings.Join(envNames, ",") != "DEEPSEEK_API_KEY,GH_TOKEN" {
		t.Fatalf("DiscoverAuthEnv = %v", envNames)
	}
	for _, name := range envNames {
		if strings.Contains(name, "secret") || strings.Contains(name, "ghp_") {
			t.Fatalf("DiscoverAuthEnv returned a value: %v", envNames)
		}
	}

	profiles := DiscoverProfilePaths(home, []string{
		"~/.local/share/opencode/auth.json",
		"~/.claude",
		"~/missing-profile",
		filepath.Join(home, ".local", "share", "opencode", "auth.json"),
	})
	if len(profiles) != 3 || !samePath(profiles[0], authFile) || !samePath(profiles[1], claudeDir) || !samePath(profiles[2], authFile) {
		t.Fatalf("DiscoverProfilePaths = %v", profiles)
	}
	// Profile discovery does not depend on env credentials, and vice versa.
	if found := DiscoverProfilePaths(home, []string{"~/.missing"}); len(found) != 0 {
		t.Fatalf("unexpected profiles: %v", found)
	}
	if found := DiscoverAuthEnv(nil, []string{"DEEPSEEK_API_KEY"}); len(found) != 0 {
		t.Fatalf("unexpected env auth without env: %v", found)
	}
	if got := ExpandTilde(home, "~/x"); !samePath(got, filepath.Join(home, "x")) {
		t.Fatalf("ExpandTilde = %q", got)
	}
	if got := ExpandTilde(home, "~"); got != home {
		t.Fatalf("ExpandTilde bare = %q", got)
	}
	if got := ExpandTilde(home, "/absolute"); got != "/absolute" {
		t.Fatalf("ExpandTilde absolute = %q", got)
	}
	parts := SplitPathList(strings.Join([]string{"/a b", "", "/c d"}, string(os.PathListSeparator)) + string(os.PathListSeparator))
	if len(parts) != 2 || parts[0] != "/a b" || parts[1] != "/c d" {
		t.Fatalf("SplitPathList = %v", parts)
	}
	defaults := DefaultToolDirs(home)
	if len(defaults) != 2 || !samePath(defaults[0], filepath.Join(home, ".opencode", "bin")) ||
		!samePath(defaults[1], filepath.Join(home, ".local", "bin")) {
		t.Fatalf("DefaultToolDirs = %v", defaults)
	}
	if len(DefaultToolDirs("")) != 0 {
		t.Fatalf("DefaultToolDirs empty home = %v", DefaultToolDirs(""))
	}
}

func TestBaseEnvironmentStripsSecretsAndProfile(t *testing.T) {
	base := BaseEnvironment([]string{
		"PATH=/usr/bin",
		"HOME=/home/person",
		"DEEPSEEK_API_KEY=sk-secret",
		"OPENCODE_CONFIG=/home/person/config.json",
		"SYSTEMROOT=C:\\Windows",
		"LANG=C.UTF-8",
		"TEMP=/tmp/shared",
	})
	joined := strings.Join(base, "\n")
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "LANG=C.UTF-8") || !strings.Contains(joined, "SYSTEMROOT=C:\\Windows") {
		t.Fatalf("safe variables missing: %v", base)
	}
	for _, forbidden := range []string{"HOME=", "DEEPSEEK_API_KEY", "OPENCODE_CONFIG", "TEMP="} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("base environment kept %q: %v", forbidden, base)
		}
	}
}
