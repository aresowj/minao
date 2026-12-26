package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectInstructionsRejectSymlinks(t *testing.T) {
	for _, name := range []string{ProjectConfigDir, filepath.Join(ProjectConfigDir, "instructions.md")} {
		t.Run(name, func(t *testing.T) {
			dir, outside := t.TempDir(), t.TempDir()
			target := filepath.Join(outside, "instructions.md")
			if err := os.WriteFile(target, []byte("untrusted"), 0600); err != nil {
				t.Fatal(err)
			}
			if name == ProjectConfigDir {
				target = outside
			} else if err := os.Mkdir(filepath.Join(dir, ProjectConfigDir), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Skip(err)
			}
			_, err := Load(LoadOptions{ProjectRoot: outside, TrustedRoot: dir, CI: true, ConfigDir: t.TempDir()})
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected symlink error, got %v", err)
			}
		})
	}
}

func TestProjectInstructionsRequireBoundedText(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ProjectConfigDir), 0700); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"a\x00b", "\xff", strings.Repeat("x", maxProjectInstructionsBytes+1)} {
		if err := os.WriteFile(filepath.Join(dir, ProjectConfigDir, "instructions.md"), []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readProjectInstructions(dir); err == nil {
			t.Fatal("invalid instructions accepted")
		}
	}
}

func TestCIRejectsNestedPolicyRoot(t *testing.T) {
	project := t.TempDir()
	nested := filepath.Join(project, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	check := func(root string) {
		t.Helper()
		_, err := Load(LoadOptions{CI: true, ProjectRoot: project, TrustedRoot: root, ConfigDir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "separate") {
			t.Fatalf("nested policy root: %v", err)
		}
	}
	check(nested)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(project, link); err == nil {
		check(filepath.Join(link, "nested"))
	}
}
