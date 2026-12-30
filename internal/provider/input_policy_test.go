package provider

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadTrustedExclusionsAndMinAignore(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, projectConfigPath(root), `{
	  "version": 2,
	  "exclusions": ["config-excluded/**"],
	  "includeUntracked": false
	}`)
	writeTestFile(t, filepath.Join(root, ".minaoignore"), "# trusted policy\n\n*.tmp\n!never-widen.txt\nprivate/**\n")
	writeTestFile(t, filepath.Join(root, ".minao", ".minaoignore"), "nested-policy/**\n")

	cfg, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        root,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.IncludeUntracked == nil || *cfg.IncludeUntracked {
		t.Fatalf("includeUntracked = %v, want false", cfg.IncludeUntracked)
	}
	if cfg.IncludeUntrackedEnabled() {
		t.Fatal("IncludeUntrackedEnabled = true, want false")
	}
	want := []string{"config-excluded/**", "*.tmp", "private/**", "nested-policy/**"}
	if got := strings.Join(cfg.InputExclusions(), "|"); got != strings.Join(want, "|") {
		t.Fatalf("exclusions = %q, want %q", got, strings.Join(want, "|"))
	}
	copied := cfg.InputExclusions()
	copied[0] = "mutated"
	if cfg.Exclusions[0] == "mutated" {
		t.Fatal("InputExclusions returned an aliased slice")
	}
}

func TestUntrustedMinAignoreIsNeverReadAsPolicy(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, ".minaoignore"), "untrusted/**\n")
	writeTestFile(t, projectConfigPath(root), `{"version":2,"exclusions":["untrusted-config/**"]}`)
	cfg, err := Load(LoadOptions{
		ConfigDir:   emptyConfigDir(t),
		ProjectRoot: root,
	})
	if err != nil {
		t.Fatalf("Load untrusted: %v", err)
	}
	if len(cfg.Exclusions) != 0 {
		t.Fatalf("untrusted project policy leaked: %v", cfg.Exclusions)
	}
	if !cfg.IncludeUntrackedEnabled() {
		t.Fatal("default untracked inclusion should remain enabled")
	}

	trustedRoot := t.TempDir()
	writeTestFile(t, filepath.Join(trustedRoot, ".minaoignore"), "trusted/**\n")
	writeTestFile(t, filepath.Join(trustedRoot, ".minao", "config.json"), `{"version":2,"includeUntracked":true}`)
	cfg, err = Load(LoadOptions{
		ConfigDir:   emptyConfigDir(t),
		ProjectRoot: root,
		TrustedRoot: trustedRoot,
	})
	if err != nil {
		t.Fatalf("Load trusted root: %v", err)
	}
	if got := strings.Join(cfg.Exclusions, "|"); got != "trusted/**" {
		t.Fatalf("exclusions = %q, want only trusted root pattern", got)
	}
	if cfg.IncludeUntracked == nil || !*cfg.IncludeUntracked {
		t.Fatalf("trusted includeUntracked override = %v, want true", cfg.IncludeUntracked)
	}
}

func TestMinAignoreValidationAndVersioning(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, projectConfigPath(root), `{"version":2}`)
	writeTestFile(t, filepath.Join(root, ".minaoignore"), "{a,b}.txt\n")
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        root,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), ".minaoignore") {
		t.Fatalf("invalid .minaoignore error = %v", err)
	}

	v1 := t.TempDir()
	writeTestFile(t, projectConfigPath(v1), `{"version":1,"exclusions":["docs/**"]}`)
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        v1,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), "require config version") {
		t.Fatalf("v1 exclusions error = %v", err)
	}

	v1Flag := t.TempDir()
	writeTestFile(t, projectConfigPath(v1Flag), `{"version":1,"includeUntracked":false}`)
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        v1Flag,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), "require config version") {
		t.Fatalf("v1 includeUntracked error = %v", err)
	}

	badConfig := t.TempDir()
	writeTestFile(t, projectConfigPath(badConfig), `{"version":2,"exclusions":["{a,b}.txt"]}`)
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        badConfig,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), "exclusions") {
		t.Fatalf("invalid config exclusion error = %v", err)
	}
}

func TestMinAignoreCannotBeSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require privileges on Windows")
	}
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	writeTestFile(t, target, "docs/**\n")
	if err := os.Symlink(target, filepath.Join(root, ".minaoignore")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        root,
		TrustProjectConfig: true,
	}); err == nil || !strings.Contains(err.Error(), "without symlinks") {
		t.Fatalf("symlink .minaoignore error = %v", err)
	}
}

func TestLoadMinAignoreEscapedTrailingSpace(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, projectConfigPath(root), `{"version":2}`)
	writeTestFile(t, filepath.Join(root, ".minaoignore"), "foo\\ \n")
	cfg, err := Load(LoadOptions{
		ConfigDir:          emptyConfigDir(t),
		ProjectRoot:        root,
		TrustProjectConfig: true,
	})
	if err != nil {
		t.Fatalf("Load escaped trailing space: %v", err)
	}
	if len(cfg.Exclusions) != 1 || cfg.Exclusions[0] != "foo\\ " {
		t.Fatalf("exclusions = %q, want escaped trailing-space pattern", cfg.Exclusions)
	}
}
