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

// Exercise the consumer's actual Bash block with offline public and private releases.
func TestConsumerInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner workflow")
	}
	workflow := readParityFile(t, "examples/github/on-demand-pr-review.yml")
	_, step, ok := strings.Cut(workflow, "- &install\n")
	if !ok || strings.Count(workflow, "- *install\n") != 2 || strings.Count(workflow, "secrets.MINAO_RELEASE_TOKEN") != 1 {
		t.Fatal("expected a shared install step with a single optional release token")
	}
	_, body, ok := strings.Cut(step, "run: |\n")
	if !ok {
		t.Fatal("missing install script")
	}
	script, _, _ := strings.Cut(body, "\n      - name:")
	fixture := t.TempDir()
	writeFile := func(name, content string, mode os.FileMode) {
		path := filepath.Join(fixture, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, content string) {
		writeFile(name, content, 0755)
	}
	write("gh", `#!/bin/bash
set -eu
[[ "$GH_TOKEN" == test && "$*" == "release download v1.2.3 --repo aresowj/minao --pattern minao_1.2.3_linux_$ARCH.tar.gz" ]]
cp "$FIXTURE/$SOURCE_ARCHIVE" "$7"
`)
	write("curl", `#!/bin/bash
set -eu
[[ -z "${GH_TOKEN:-}" ]]
out=""
url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --output|-o) out="$2"; shift 2 ;;
    --retry) shift 2 ;;
    --proto) [[ "$2" == "=https" ]]; shift 2 ;;
    --fail|--location|--silent|--show-error|--tlsv1.2) shift ;;
    "https://github.com/aresowj/minao/releases/download/v1.2.3/minao_1.2.3_linux_${ARCH}.tar.gz") url=1; shift ;;
    *) echo "unexpected curl argument: $1" >&2; exit 1 ;;
  esac
done
[[ -n "$out" && "$url" == 1 ]]
cp "$FIXTURE/$SOURCE_ARCHIVE" "$out"
`)
	write("minao", `#!/bin/bash
[[ -z "${GH_TOKEN:-}" && "$1" == --version ]] || exit 1
echo "minao $BINARY_VERSION"
`)
	write("actions/claude/action.yml", "name: fixture")
	archive := exec.Command("tar", "-czf", "bundle.tar.gz", "minao", "actions/claude/action.yml")
	archive.Dir = fixture
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	writeFile("malformed.tar.gz", "not a gzip release archive\n", 0644)
	digestOf := func(name string) string {
		data, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	digest := digestOf("bundle.tar.gz")
	malformedDigest := digestOf("malformed.tar.gz")
	for _, tc := range []struct {
		name, runner, arch, pin, token, version string
		source                                  string
		success, extracted                      bool
	}{
		{"public x64", "X64", "amd64", digest, "", "1.2.3", "bundle.tar.gz", true, true},
		{"public arm", "ARM64", "arm64", digest, "", "1.2.3", "bundle.tar.gz", true, true},
		{"private x64", "X64", "amd64", digest, "test", "1.2.3", "bundle.tar.gz", true, true},
		{"private arm", "ARM64", "arm64", digest, "test", "1.2.3", "bundle.tar.gz", true, true},
		{"tampered public", "X64", "amd64", strings.Repeat("0", 64), "", "1.2.3", "bundle.tar.gz", false, false},
		{"tampered private", "X64", "amd64", strings.Repeat("0", 64), "test", "1.2.3", "bundle.tar.gz", false, false},
		{"unpinned", "ARM64", "arm64", "", "", "1.2.3", "bundle.tar.gz", false, false},
		{"unsupported", "X86", "amd64", digest, "", "1.2.3", "bundle.tar.gz", false, false},
		{"wrong binary", "X64", "amd64", digest, "", "1.2.4", "bundle.tar.gz", false, true},
		{"malformed archive", "X64", "amd64", malformedDigest, "", "1.2.3", "malformed.tar.gz", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{
				"PATH=" + fixture + ":" + os.Getenv("PATH"),
				"FIXTURE=" + fixture,
				"SOURCE_ARCHIVE=" + tc.source,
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
			for _, path := range []string{"minao", "actions/claude/action.yml"} {
				if _, err := os.Stat(filepath.Join(cmd.Dir, path)); (err == nil) != tc.extracted {
					t.Errorf("unexpected extraction for %s: %v", path, err)
				}
			}
		})
	}
}
