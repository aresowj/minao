package parity

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Exercise the consumer's actual Bash block with an offline private release.
func TestConsumerInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner workflow")
	}
	workflow := readParityFile(t, "examples/github/on-demand-pr-review.yml")
	_, step, ok := strings.Cut(workflow, "- &install\n")
	if !ok || strings.Count(workflow, "- *install\n") != 2 || strings.Count(workflow, "secrets.FRESHAYES_RELEASE_TOKEN") != 1 {
		t.Fatal("expected a shared install step with a scoped release token")
	}
	_, body, ok := strings.Cut(step, "run: |\n")
	if !ok {
		t.Fatal("missing install script")
	}
	script, _, _ := strings.Cut(body, "\n      - name:")
	fixture := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(fixture, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("gh", `#!/bin/bash
set -eu
[[ "$GH_TOKEN" == test && "$*" == "release download v1.2.3 --repo aresowj/freshayes --pattern freshayes_1.2.3_linux_$ARCH.tar.gz" ]]
cp "$FIXTURE/bundle.tar.gz" "$7"
`)
	write("freshayes", `#!/bin/bash
[[ -z "$GH_TOKEN" && "$1" == --version ]] || exit 1
echo "freshayes $BINARY_VERSION"
`)
	write("actions/claude/action.yml", "name: fixture")
	archive := exec.Command("tar", "-czf", "bundle.tar.gz", "freshayes", "actions/claude/action.yml")
	archive.Dir = fixture
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(filepath.Join(fixture, "bundle.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	for _, tc := range []struct {
		name, runner, arch, pin, token, version string
		success, extracted                      bool
	}{
		{"x64", "X64", "amd64", digest, "test", "1.2.3", true, true},
		{"arm", "ARM64", "arm64", digest, "test", "1.2.3", true, true},
		{"tampered", "X64", "amd64", strings.Repeat("0", 64), "test", "1.2.3", false, false},
		{"unpinned", "ARM64", "arm64", "", "test", "1.2.3", false, false},
		{"missing token", "X64", "amd64", digest, "", "1.2.3", false, false},
		{"unsupported", "X86", "amd64", digest, "test", "1.2.3", false, false},
		{"wrong binary", "X64", "amd64", digest, "test", "1.2.4", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + fixture + ":" + os.Getenv("PATH"),
				"FIXTURE=" + fixture,
				"ARCH=" + tc.arch,
				"RUNNER_ARCH=" + tc.runner,
				"RELEASE_VERSION=1.2.3",
				"GH_TOKEN=" + tc.token,
				"BINARY_VERSION=" + tc.version,
				"SHA256_" + strings.ToUpper(tc.arch) + "=" + tc.pin,
			}
			if out, err := cmd.CombinedOutput(); (err == nil) != tc.success {
				t.Fatalf("install: %v: %s", err, out)
			}
			for _, path := range []string{"freshayes", "actions/claude/action.yml"} {
				if _, err := os.Stat(filepath.Join(cmd.Dir, path)); (err == nil) != tc.extracted {
					t.Errorf("unexpected extraction for %s: %v", path, err)
				}
			}
		})
	}
}
