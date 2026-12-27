package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// ErrNotFound reports that no native executable was found for a name.
var ErrNotFound = errors.New("runtime: executable not found")

// TempRoot is a private per-run directory (0700 on Unix) removed as a unit.
type TempRoot struct {
	mu     sync.Mutex
	path   string
	closed bool
}

// NewTempRoot creates a private temporary root under parent, or the system
// temp directory when parent is empty.
func NewTempRoot(parent string) (*TempRoot, error) {
	dir, err := os.MkdirTemp(parent, "minao-")
	if err != nil {
		return nil, fmt.Errorf("runtime: create private temp root: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("runtime: secure private temp root: %w", err)
	}
	return &TempRoot{path: dir}, nil
}

// Path returns the root directory path. It remains readable after Cleanup.
func (t *TempRoot) Path() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.path
}

// Dir creates and returns a private subdirectory under the root. Relative
// paths escaping the root are rejected.
func (t *TempRoot) Dir(rel string) (string, error) {
	if t == nil {
		return "", errors.New("runtime: nil temp root")
	}
	clean, err := privateRelativePath(rel)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", errors.New("runtime: temp root is closed")
	}
	path := filepath.Join(t.path, clean)
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("runtime: create private directory: %w", err)
	}
	return path, nil
}

// WriteFile writes a file inside the root with the requested permissions,
// creating parent directories privately. Relative paths escaping the root are
// rejected.
func (t *TempRoot) WriteFile(rel string, data []byte, perm os.FileMode) (string, error) {
	if t == nil {
		return "", errors.New("runtime: nil temp root")
	}
	clean, err := privateRelativePath(rel)
	if err != nil {
		return "", err
	}
	if perm == 0 {
		perm = 0o600
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", errors.New("runtime: temp root is closed")
	}
	path := filepath.Join(t.path, clean)
	if parent := filepath.Dir(path); parent != t.path {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", fmt.Errorf("runtime: create private directory: %w", err)
		}
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return "", fmt.Errorf("runtime: write private file: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("runtime: write private file: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("runtime: close private file: %w", err)
	}
	if err := os.Chmod(path, perm); err != nil {
		return "", fmt.Errorf("runtime: chmod private file: %w", err)
	}
	return path, nil
}

// Cleanup removes the root and everything inside it. Repeated calls are safe.
func (t *TempRoot) Cleanup() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	if err := os.RemoveAll(t.path); err != nil {
		return fmt.Errorf("runtime: remove private temp root: %w", err)
	}
	return nil
}

func privateRelativePath(rel string) (string, error) {
	if rel == "" || strings.ContainsRune(rel, 0) {
		return "", errors.New("runtime: private path must not be empty")
	}
	if filepath.VolumeName(rel) != "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) {
		return "", fmt.Errorf("runtime: private path %q must be relative", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("runtime: private path %q escapes its root", rel)
	}
	return clean, nil
}

// EnvironmentOptions configures an isolated child environment.
type EnvironmentOptions struct {
	// TempParent is the parent directory for the private temporary root.
	TempParent string
	// PreserveProfile keeps the runner's native HOME/XDG/gh/git config when
	// true. The default is false: homes and config dirs point into the private
	// root so runner credentials and executable settings are not inherited.
	PreserveProfile bool
	// Home is the runner's real home used by DefaultToolDirs and tilde
	// expansion; empty uses os.UserHomeDir.
	Home string
	// Source is the environment to read safe settings and opt-in forwarded
	// values from. A nil Source uses os.Environ().
	Source []string
	// ToolDirs are explicit directories prepended to PATH, in order.
	ToolDirs []string
	// Forward lists environment variable names copied from Source. Only these
	// and Credentials cross into the child environment.
	Forward []string
	// Credentials are explicit opt-in values supplied by the caller, for
	// example from a secret store or workflow secret. They are forwarded and
	// registered with the environment's Redactor.
	Credentials map[string]string
	// Extra adds non-secret child variables. Secret-looking names are still
	// registered with the Redactor.
	Extra map[string]string
	// Remove deletes variables after construction.
	Remove []string
}

// Environment is an isolated child environment backed by a private TempRoot.
type Environment struct {
	root     *TempRoot
	home     string
	isolated bool
	binDir   string
	tmpDir   string
	env      *envSet
	redactor *Redactor
}

// BuildEnvironment constructs an isolated environment and its private root.
// The child receives only safe baseline variables, config/tool paths inside
// the private root (unless PreserveProfile is set), and the explicitly opted-in
// Forward/Credentials values. Always call Close.
func BuildEnvironment(opts EnvironmentOptions) (*Environment, error) {
	home := opts.Home
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	source := opts.Source
	if source == nil {
		source = os.Environ()
	}

	root, err := NewTempRoot(opts.TempParent)
	if err != nil {
		return nil, err
	}
	cleanupOnError := func(err error) (*Environment, error) {
		_ = root.Cleanup()
		return nil, err
	}

	privateHome, err := root.Dir("home")
	if err != nil {
		return cleanupOnError(err)
	}
	privateDirs := []string{
		"home/.config",
		"home/.local/share/opencode",
		"home/.local/state",
		"home/.cache",
		"tmp",
		"bin",
		"gh-config",
	}
	for _, rel := range privateDirs {
		if _, err := root.Dir(rel); err != nil {
			return cleanupOnError(err)
		}
	}
	gitConfigPath, err := root.WriteFile("gitconfig", nil, 0o600)
	if err != nil {
		return cleanupOnError(err)
	}
	binDir := filepath.Join(root.Path(), "bin")
	tmpDir := filepath.Join(root.Path(), "tmp")

	env := newEnvSet(BaseEnvironment(source))
	if opts.PreserveProfile {
		for _, name := range profileEnvNames {
			if value, ok := lookupEnvValue(source, name); ok {
				env.set(name, value)
			}
		}
	} else {
		env.set("HOME", privateHome)
		env.set("XDG_CONFIG_HOME", filepath.Join(privateHome, ".config"))
		env.set("XDG_DATA_HOME", filepath.Join(privateHome, ".local", "share"))
		env.set("XDG_STATE_HOME", filepath.Join(privateHome, ".local", "state"))
		env.set("XDG_CACHE_HOME", filepath.Join(privateHome, ".cache"))
		env.set("GIT_CONFIG_GLOBAL", gitConfigPath)
		env.set("GIT_CONFIG_SYSTEM", os.DevNull)
		env.set("GH_CONFIG_DIR", filepath.Join(root.Path(), "gh-config"))
		if runtime.GOOS == "windows" {
			env.set("USERPROFILE", privateHome)
			env.set("APPDATA", filepath.Join(privateHome, "AppData", "Roaming"))
			env.set("LOCALAPPDATA", filepath.Join(privateHome, "AppData", "Local"))
		}
	}

	// Temp remains private in both modes so harness scratch files do not leak
	// into a shared host temp directory.
	env.set("TMPDIR", tmpDir)
	env.set("TEMP", tmpDir)
	env.set("TMP", tmpDir)

	pathDirs := make([]string, 0, len(opts.ToolDirs)+1)
	for _, dir := range opts.ToolDirs {
		if strings.TrimSpace(dir) != "" {
			pathDirs = append(pathDirs, dir)
		}
	}
	pathDirs = append(pathDirs, binDir)
	if pathEnv, ok := lookupEnvValue(source, "PATH"); ok {
		pathDirs = append(pathDirs, FilterNativeDirs(SplitPathList(pathEnv))...)
	}
	pathDirs = dedupeStrings(pathDirs)
	env.set("PATH", strings.Join(pathDirs, string(os.PathListSeparator)))

	redactor := NewRedactor()
	for _, name := range opts.Forward {
		if err := validateEnvName(name); err != nil {
			return cleanupOnError(err)
		}
		value, ok := lookupEnvValue(source, name)
		if !ok || value == "" {
			continue
		}
		env.set(name, value)
		redactor.AddSecrets(value)
	}
	for _, name := range sortedKeys(opts.Credentials) {
		value := opts.Credentials[name]
		if err := validateEnvName(name); err != nil {
			return cleanupOnError(err)
		}
		if err := validateEnvValue(value); err != nil {
			return cleanupOnError(err)
		}
		if value == "" {
			env.unset(name)
			continue
		}
		env.set(name, value)
		redactor.AddSecrets(value)
	}
	for _, name := range sortedKeys(opts.Extra) {
		value := opts.Extra[name]
		if err := validateEnvName(name); err != nil {
			return cleanupOnError(err)
		}
		if err := validateEnvValue(value); err != nil {
			return cleanupOnError(err)
		}
		env.set(name, value)
		if isSecretEnvName(name) {
			redactor.AddSecrets(value)
		}
	}
	for _, name := range opts.Remove {
		env.unset(name)
	}
	// Executable settings from a runner profile or target must never reach a
	// child, even if PreserveProfile or Forward requested them.
	env.unset("OPENCODE_CONFIG")
	env.unset("OPENCODE_CONFIG_DIR")

	return &Environment{
		root:     root,
		home:     privateHome,
		isolated: !opts.PreserveProfile,
		binDir:   binDir,
		tmpDir:   tmpDir,
		env:      env,
		redactor: redactor,
	}, nil
}

var profileEnvNames = []string{
	"HOME",
	"USERPROFILE",
	"APPDATA",
	"LOCALAPPDATA",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_STATE_HOME",
	"XDG_CACHE_HOME",
	"GIT_CONFIG_GLOBAL",
	"GIT_CONFIG_SYSTEM",
	"GH_CONFIG_DIR",
}

// Env returns a copy of the child environment in deterministic order.
func (e *Environment) Env() []string {
	if e == nil || e.env == nil {
		return nil
	}
	return e.env.list()
}

// Lookup returns a variable from the child environment.
func (e *Environment) Lookup(key string) (string, bool) {
	if e == nil || e.env == nil {
		return "", false
	}
	return e.env.get(key)
}

// Root returns the private temporary root. It is nil only for a nil receiver.
func (e *Environment) Root() *TempRoot {
	if e == nil {
		return nil
	}
	return e.root
}

// RootPath returns the private root directory path.
func (e *Environment) RootPath() string {
	if e == nil || e.root == nil {
		return ""
	}
	return e.root.Path()
}

// Home returns the effective HOME path for the child.
func (e *Environment) Home() string {
	if value, ok := e.Lookup("HOME"); ok {
		return value
	}
	return ""
}

// Isolated reports whether HOME/config paths were redirected into the private
// root instead of preserving the runner's native profile.
func (e *Environment) Isolated() bool {
	return e != nil && e.isolated
}

// BinDir is the private tool staging directory inside the root.
func (e *Environment) BinDir() string {
	if e == nil {
		return ""
	}
	return e.binDir
}

// TempDir is the private temporary directory inside the root.
func (e *Environment) TempDir() string {
	if e == nil {
		return ""
	}
	return e.tmpDir
}

// WritePrivateFile stages a file inside the private root, for example an auth
// file seeded only with this run's opt-in credentials.
func (e *Environment) WritePrivateFile(rel string, data []byte, perm os.FileMode) (string, error) {
	if e == nil || e.root == nil {
		return "", errors.New("runtime: nil environment")
	}
	return e.root.WriteFile(rel, data, perm)
}

// Redactor masks this environment's opt-in credential values and common token
// shapes before text is logged or shown in a diagnostic.
func (e *Environment) Redactor() *Redactor {
	if e == nil || e.redactor == nil {
		return NewRedactor()
	}
	return e.redactor
}

// Close removes the private root. Repeated calls are safe.
func (e *Environment) Close() error {
	if e == nil || e.root == nil {
		return nil
	}
	return e.root.Cleanup()
}

var safeEnvNames = map[string]bool{
	"PATH":       true,
	"PATHEXT":    true,
	"SYSTEMROOT": true,
	"WINDIR":     true,
	"COMSPEC":    true,
	"OS":         true,
	"LANG":       true,
	"LC_ALL":     true,
	"LC_CTYPE":   true,
	"TZ":         true,
}

// CloneEnv returns a copy of source while preserving the distinction between a
// nil slice and an explicitly empty one. Callers use a non-nil empty source to
// disable host environment fallback.
func CloneEnv(source []string) []string {
	if source == nil {
		return nil
	}
	cloned := make([]string, len(source))
	copy(cloned, source)
	return cloned
}

// BaseEnvironment returns a minimal allowlisted environment from source with
// no credentials, profile paths, or executable settings.
func BaseEnvironment(source []string) []string {
	base := newEnvSet(nil)
	for _, entry := range source {
		key, value, ok := splitEnvEntry(entry)
		if !ok {
			continue
		}
		if safeEnvNames[strings.ToUpper(key)] {
			base.set(key, value)
		}
	}
	return base.list()
}

type envEntry struct {
	key   string
	value string
}

type envSet struct {
	entries map[string]envEntry
}

func newEnvSet(entries []string) *envSet {
	set := &envSet{entries: make(map[string]envEntry)}
	for _, entry := range entries {
		key, value, ok := splitEnvEntry(entry)
		if !ok {
			continue
		}
		set.set(key, value)
	}
	return set
}

func (s *envSet) set(key, value string) {
	if key == "" || strings.ContainsRune(key, '=') || strings.ContainsRune(key, 0) {
		return
	}
	s.entries[canonicalEnvKey(key)] = envEntry{key: key, value: value}
}

func (s *envSet) unset(key string) {
	if s == nil || s.entries == nil {
		return
	}
	delete(s.entries, canonicalEnvKey(key))
}

func (s *envSet) get(key string) (string, bool) {
	if s == nil || s.entries == nil {
		return "", false
	}
	entry, ok := s.entries[canonicalEnvKey(key)]
	if !ok {
		return "", false
	}
	return entry.value, true
}

func (s *envSet) list() []string {
	if s == nil || len(s.entries) == 0 {
		return []string{}
	}
	keys := make([]string, 0, len(s.entries))
	for key := range s.entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		entry := s.entries[key]
		out = append(out, entry.key+"="+entry.value)
	}
	return out
}

func canonicalEnvKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func splitEnvEntry(entry string) (string, string, bool) {
	key, value, ok := strings.Cut(entry, "=")
	if !ok || key == "" || strings.HasPrefix(entry, "=") {
		return "", "", false
	}
	return key, value, true
}

func lookupEnvValue(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		entryKey, value, ok := splitEnvEntry(env[i])
		if !ok {
			continue
		}
		if canonicalEnvKey(entryKey) == canonicalEnvKey(key) {
			return value, true
		}
	}
	return "", false
}

func validateEnvName(name string) error {
	if name == "" || strings.ContainsRune(name, '=') || strings.ContainsRune(name, 0) {
		return fmt.Errorf("runtime: invalid environment variable name %q", name)
	}
	return nil
}

func validateEnvValue(value string) error {
	if strings.ContainsRune(value, 0) {
		return errors.New("runtime: environment value contains NUL")
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// DefaultToolDirs returns the native profile tool directories that take
// precedence over PATH, newest user-local install first.
func DefaultToolDirs(home string) []string {
	if home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".opencode", "bin"),
		filepath.Join(home, ".local", "bin"),
	}
}

// SplitPathList splits a PATH-style value, preserving spaces inside entries and
// dropping empty entries.
func SplitPathList(pathEnv string) []string {
	parts := filepath.SplitList(pathEnv)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		out = append(out, part)
	}
	return out
}

// IsWSLInteropDir reports whether dir is a Windows host path exposed through
// WSL2 interop (/mnt/<drive> or below it).
func IsWSLInteropDir(dir string) bool {
	normalized := filepath.ToSlash(strings.TrimSpace(dir))
	if !strings.HasPrefix(normalized, "/mnt/") {
		return false
	}
	rest := strings.TrimPrefix(normalized, "/mnt/")
	if rest == "" {
		return false
	}
	drive, _, _ := strings.Cut(rest, "/")
	if len(drive) != 1 {
		return false
	}
	c := drive[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// FilterNativeDirs removes empty and WSL interop entries from a directory list.
func FilterNativeDirs(dirs []string) []string {
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir == "" || IsWSLInteropDir(dir) {
			continue
		}
		out = append(out, dir)
	}
	return out
}

// ExpandTilde expands a leading ~/ (or bare ~) using home.
func ExpandTilde(home, value string) string {
	if value == "~" {
		return home
	}
	if strings.HasPrefix(value, "~/") || strings.HasPrefix(value, `~\`) {
		return filepath.Join(home, value[2:])
	}
	return value
}

// DefaultSearchDirs returns the PATH search order with native profile tool
// directories first, then filtered PATH entries.
func DefaultSearchDirs(home, pathEnv string) []string {
	dirs := append([]string{}, DefaultToolDirs(home)...)
	dirs = append(dirs, FilterNativeDirs(SplitPathList(pathEnv))...)
	return dedupeStrings(dirs)
}

// candidateExecutableNames returns the file names to try for name on goos.
// On Windows PATHEXT-style extensions apply when name has no extension.
func candidateExecutableNames(name, goos, pathExt string) []string {
	if goos != "windows" || name == "" {
		return []string{name}
	}
	if filepath.Ext(name) != "" {
		return []string{name}
	}
	exts := SplitPathList(pathExt)
	if len(exts) == 0 {
		exts = []string{".COM", ".EXE", ".BAT", ".CMD"}
	}
	// PATHEXT is semicolon-separated even though filepath.SplitList uses ';'
	// on Windows; tests may call this off-Windows with a semicolon list.
	if len(exts) == 1 && strings.Contains(exts[0], ";") {
		exts = strings.Split(exts[0], ";")
	}
	names := make([]string, 0, len(exts))
	for _, ext := range exts {
		ext = strings.TrimSpace(ext)
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		names = append(names, name+ext)
	}
	if len(names) == 0 {
		return []string{name}
	}
	return names
}

func findExecutableInDirs(name string, dirs []string, goos, pathExt string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("%w: empty name", ErrNotFound)
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		if isExecutableFile(name) {
			return name, nil
		}
		return "", fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	candidates := candidateExecutableNames(name, goos, pathExt)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for _, candidate := range candidates {
			path := filepath.Join(dir, candidate)
			if isExecutableFile(path) {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("%w: %s", ErrNotFound, name)
}

// ResolveNativeBinary searches pathEnv for name, skipping WSL interop
// directories. It never consults home profile directories implicitly.
func ResolveNativeBinary(name, pathEnv string) (string, error) {
	dirs := FilterNativeDirs(SplitPathList(pathEnv))
	return findExecutableInDirs(name, dirs, runtime.GOOS, os.Getenv("PATHEXT"))
}

// ResolveBinary searches the native profile tool directories first, then
// pathEnv, trying names in order (primary followed by fallbacks).
func ResolveBinary(home, pathEnv string, names ...string) (string, error) {
	dirs := DefaultSearchDirs(home, pathEnv)
	var lastErr error
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		path, err := findExecutableInDirs(name, dirs, runtime.GOOS, os.Getenv("PATHEXT"))
		if err == nil {
			return path, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("%w", ErrNotFound)
}

// ToolStatus is the discovery result for one local tool.
type ToolStatus struct {
	Name  string
	Path  string
	Found bool
}

// DiscoverTools resolves the named tools without running them.
func DiscoverTools(home, pathEnv string, names []string) []ToolStatus {
	statuses := make([]ToolStatus, 0, len(names))
	for _, name := range names {
		status := ToolStatus{Name: name}
		if path, err := ResolveBinary(home, pathEnv, name); err == nil {
			status.Path = path
			status.Found = true
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// DiscoverAuthEnv reports which listed environment variables are non-empty.
// It returns names only, never values, and does not inspect native profiles.
func DiscoverAuthEnv(source []string, names []string) []string {
	found := make([]string, 0, len(names))
	for _, name := range names {
		if value, ok := lookupEnvValue(source, name); ok && value != "" {
			found = append(found, name)
		}
	}
	return found
}

// DiscoverProfilePaths expands listed profile path patterns (~ included) and
// returns only existing paths. It never reads environment credentials; callers
// decide separately whether native profile auth is allowed.
func DiscoverProfilePaths(home string, patterns []string) []string {
	found := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if strings.TrimSpace(pattern) == "" {
			continue
		}
		expanded := ExpandTilde(home, pattern)
		if _, err := os.Lstat(expanded); err == nil {
			found = append(found, expanded)
		}
	}
	return found
}

func dedupeStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

var secretEnvNamePattern = regexp.MustCompile(`(?i)(api[-_]?key|token|secret|password|passwd|passphrase|credential|cookie|authorization|auth)$`)

func isSecretEnvName(name string) bool {
	return secretEnvNamePattern.MatchString(name)
}

// Redactor masks explicit secret values and common credential shapes. It is
// safe for concurrent use and must only be applied to logs/diagnostics, never
// to data the child must receive.
type Redactor struct {
	mu      sync.RWMutex
	secrets map[string]struct{}
}

var redactionPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{
		// Bearer tokens keep the scheme word but mask the token.
		regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]{6,}`),
		"${1} <redacted>",
	},
	{
		// Well-known provider token shapes.
		regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|AIza[A-Za-z0-9_-]{10,}|gh[pousr]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,})\b`),
		"<redacted>",
	},
	{
		// Key/value or JSON fields whose name denotes a credential.
		regexp.MustCompile(`(?i)("?(?:api[-_]?key|x[-_]?api[-_]?key|key|access[-_]?key|secret[-_]?(?:access[-_]?)?key|auth[-_]?token|bearer[-_]?token|id[-_]?token|session[-_]?token|access[-_]?token|refresh[-_]?token|token|secret|client[-_]?secret|api[-_]?secret|password|passwd|passphrase|auth|authorization|cookie|set[-_]?cookie|credentials?)"?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`),
		"${1}<redacted>",
	},
}

// NewRedactor creates a Redactor seeded with explicit secret values.
func NewRedactor(secrets ...string) *Redactor {
	r := &Redactor{secrets: make(map[string]struct{})}
	r.AddSecrets(secrets...)
	return r
}

// AddSecrets registers explicit values to mask. Values shorter than four bytes
// are ignored to avoid corrupting unrelated text.
func (r *Redactor) AddSecrets(values ...string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.secrets == nil {
		r.secrets = make(map[string]struct{})
	}
	for _, value := range values {
		if len(value) < 4 || value == "<redacted>" {
			continue
		}
		r.secrets[value] = struct{}{}
	}
}

// Redact returns text with registered secrets and token shapes masked.
func (r *Redactor) Redact(text string) string {
	if r != nil {
		r.mu.RLock()
		secrets := make([]string, 0, len(r.secrets))
		for secret := range r.secrets {
			secrets = append(secrets, secret)
		}
		r.mu.RUnlock()
		sort.Slice(secrets, func(i, j int) bool {
			if len(secrets[i]) == len(secrets[j]) {
				return secrets[i] < secrets[j]
			}
			return len(secrets[i]) > len(secrets[j])
		})
		for _, secret := range secrets {
			text = strings.ReplaceAll(text, secret, "<redacted>")
		}
	}
	for _, pattern := range redactionPatterns {
		text = pattern.re.ReplaceAllString(text, pattern.repl)
	}
	return text
}

// RedactBytes applies Redact to a byte slice.
func (r *Redactor) RedactBytes(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	return []byte(r.Redact(string(data)))
}
