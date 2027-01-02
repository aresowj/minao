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

func TestReusableWorkflowInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner workflow")
	}
	workflow := readParityFile(t, ".github/workflows/pr-review.yml")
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
case "${1:-}" in
  release)
    case "${2:-}" in
      view)
        [[ "${GH_TOKEN:-}" == "$EXPECTED_RELEASE_TOKEN" ]]
        [[ "$*" == "release view --repo aresowj/minao --json tagName --jq .tagName" ]]
        printf '%s\n' "$LATEST_TAG"
        ;;
      download)
        [[ "${GH_TOKEN:-}" == "$EXPECTED_RELEASE_TOKEN" ]]
        shift 2
        tag="${1:-}"; shift
        [[ "$tag" == "v${EXPECTED_VERSION}" ]]
        want_repo=0
        patterns=()
        while [[ $# -gt 0 ]]; do
          case "$1" in
            --repo) [[ "$2" == "aresowj/minao" ]]; want_repo=1; shift 2 ;;
            --pattern) patterns+=("$2"); shift 2 ;;
            *) echo "unexpected gh release download arg: $1" >&2; exit 1 ;;
          esac
        done
        [[ "$want_repo" == 1 ]]
        for p in "${patterns[@]}"; do
          case "$p" in
            "minao_${EXPECTED_VERSION}_linux_${ARCH}.tar.gz")
              cp "$FIXTURE/$SOURCE_ARCHIVE" "$p"
              ;;
            checksums.txt)
              [[ "${EXPECT_CHECKSUMS:-1}" == "1" ]] || { echo "unexpected checksums.txt download" >&2; exit 1; }
              cp "$FIXTURE/$SOURCE_CHECKSUMS" "$p"
              ;;
            *)
              echo "unexpected gh download pattern: $p" >&2
              exit 1
              ;;
          esac
        done
        ;;
      *)
        echo "unexpected gh release subcommand: $*" >&2
        exit 1
        ;;
    esac
    ;;
  attestation)
    [[ "${2:-}" == "verify" ]]
    [[ "${EXPECT_ATTESTATION:-1}" == "1" ]] || { echo "unexpected attestation verify" >&2; exit 1; }
    [[ "${GH_TOKEN:-}" == "${EXPECTED_ATTESTATION_TOKEN:-}" ]]
    [[ "$*" == "attestation verify minao_${EXPECTED_VERSION}_linux_${ARCH}.tar.gz --repo aresowj/minao --signer-workflow aresowj/minao/.github/workflows/release.yml" ]]
    [[ "${ATTESTATION_FAIL:-0}" == "0" ]] || exit 1
    ;;
  *)
    echo "unexpected gh command: $*" >&2
    exit 1
    ;;
esac
`)
	write("curl", `#!/bin/bash
set -eu
[[ -z "${GH_TOKEN:-}" ]]
out=""
write_out=""
url=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --output|-o) out="$2"; shift 2 ;;
    --write-out) write_out="$2"; shift 2 ;;
    --retry) shift 2 ;;
    --proto) [[ "$2" == "=https" ]]; shift 2 ;;
    --fail|--location|--silent|--show-error|--tlsv1.2) shift ;;
    *) url="$1"; shift ;;
  esac
done
if [[ "$url" == "https://github.com/aresowj/minao/releases/latest" ]]; then
  [[ "$out" == "/dev/null" && "$write_out" == "%{url_effective}" ]]
  printf '%s' "https://github.com/aresowj/minao/releases/tag/${LATEST_TAG}"
  exit 0
fi
case "$url" in
  "https://github.com/aresowj/minao/releases/download/v${EXPECTED_VERSION}/minao_${EXPECTED_VERSION}_linux_${ARCH}.tar.gz")
    cp "$FIXTURE/$SOURCE_ARCHIVE" "$out"
    ;;
  "https://github.com/aresowj/minao/releases/download/v${EXPECTED_VERSION}/checksums.txt")
    [[ "${EXPECT_CHECKSUMS:-1}" == "1" ]] || { echo "unexpected checksums.txt download" >&2; exit 1; }
    cp "$FIXTURE/$SOURCE_CHECKSUMS" "$out"
    ;;
  *)
    echo "unexpected curl url: $url" >&2
    exit 1
    ;;
esac
`)
	write("minao", `#!/bin/bash
[[ -z "${GH_TOKEN:-}" && -z "${ATTESTATION_TOKEN:-}" && "$1" == --version ]] || exit 1
echo "minao $BINARY_VERSION"
`)
	write("actions/claude/action.yml", "name: fixture")
	archive := exec.Command("tar", "-czf", "bundle.tar.gz", "minao", "actions/claude/action.yml")
	archive.Dir = fixture
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	writeFile("tampered.tar.gz", "tampered archive contents\n", 0644)
	digestOf := func(name string) string {
		data, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(data))
	}
	digest := digestOf("bundle.tar.gz")
	writeFile("checksums-1.2.3-amd64.txt", fmt.Sprintf("%s  minao_1.2.3_linux_amd64.tar.gz\n", digest), 0644)
	writeFile("checksums-1.2.3-arm64.txt", fmt.Sprintf("%s  minao_1.2.3_linux_arm64.tar.gz\n", digest), 0644)
	writeFile("checksums-tampered.txt", fmt.Sprintf("%s  minao_1.2.3_linux_amd64.tar.gz\n", strings.Repeat("0", 64)), 0644)

	for _, tc := range []struct {
		name              string
		workflowRef       string
		releaseVersion    string
		latestTag         string
		expectedVersion   string
		runner            string
		arch              string
		pin               string
		releaseToken      string
		attestationToken  string
		verifyAttestation string
		expectChecksums   string
		expectAttestation string
		attestationFail   string
		sourceArchive     string
		sourceChecksums   string
		binaryVersion     string
		success           bool
		extracted         bool
	}{
		{
			name:              "exact tag from workflow_ref with attestation",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "1",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.3",
			success:           true,
			extracted:         true,
		},
		{
			name:              "floating major tag v1 resolves latest public",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1",
			latestTag:         "v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "ARM64",
			arch:              "arm64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "1",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-arm64.txt",
			binaryVersion:     "1.2.3",
			success:           true,
			extracted:         true,
		},
		{
			name:              "floating major tag v1 resolves latest private",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1",
			latestTag:         "v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			releaseToken:      "rel-token",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "1",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.3",
			success:           true,
			extracted:         true,
		},
		{
			name:              "major mismatch failure v0 vs v1.0.0",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v0",
			latestTag:         "v1.0.0",
			expectedVersion:   "1.0.0",
			runner:            "X64",
			arch:              "amd64",
			verifyAttestation: "true",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.0.0",
			success:           false,
			extracted:         false,
		},
		{
			name:              "explicit sha256 pin override",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v0",
			releaseVersion:    "1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			pin:               digest,
			verifyAttestation: "true",
			expectChecksums:   "0",
			expectAttestation: "0",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.3",
			success:           true,
			extracted:         true,
		},
		{
			name:              "tampered archive rejected",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "0",
			sourceArchive:     "tampered.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.3",
			success:           false,
			extracted:         false,
		},
		{
			name:              "tampered checksum rejected",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "0",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-tampered.txt",
			binaryVersion:     "1.2.3",
			success:           false,
			extracted:         false,
		},
		{
			name:              "failed attestation rejected before extraction",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "1",
			attestationFail:   "1",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.3",
			success:           false,
			extracted:         false,
		},
		{
			name:              "wrong binary version rejected",
			workflowRef:       "aresowj/minao/.github/workflows/pr-review.yml@v1.2.3",
			expectedVersion:   "1.2.3",
			runner:            "X64",
			arch:              "amd64",
			attestationToken:  "att-token",
			verifyAttestation: "true",
			expectChecksums:   "1",
			expectAttestation: "1",
			sourceArchive:     "bundle.tar.gz",
			sourceChecksums:   "checksums-1.2.3-amd64.txt",
			binaryVersion:     "1.2.4",
			success:           false,
			extracted:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", script)
			cmd.Dir = t.TempDir()
			expectedAttestationToken := tc.attestationToken
			if tc.releaseToken != "" {
				expectedAttestationToken = tc.releaseToken
			}
			cmd.Env = []string{
				"PATH=" + fixture + ":" + os.Getenv("PATH"),
				"FIXTURE=" + fixture,
				"WORKFLOW_REF=" + tc.workflowRef,
				"RELEASE_VERSION=" + tc.releaseVersion,
				"LATEST_TAG=" + tc.latestTag,
				"EXPECTED_VERSION=" + tc.expectedVersion,
				"RUNNER_ARCH=" + tc.runner,
				"ARCH=" + tc.arch,
				"SHA256_" + strings.ToUpper(tc.arch) + "=" + tc.pin,
				"GH_TOKEN=" + tc.releaseToken,
				"EXPECTED_RELEASE_TOKEN=" + tc.releaseToken,
				"ATTESTATION_TOKEN=" + tc.attestationToken,
				"EXPECTED_ATTESTATION_TOKEN=" + expectedAttestationToken,
				"VERIFY_ATTESTATION=" + tc.verifyAttestation,
				"EXPECT_CHECKSUMS=" + tc.expectChecksums,
				"EXPECT_ATTESTATION=" + tc.expectAttestation,
				"ATTESTATION_FAIL=" + tc.attestationFail,
				"SOURCE_ARCHIVE=" + tc.sourceArchive,
				"SOURCE_CHECKSUMS=" + tc.sourceChecksums,
				"BINARY_VERSION=" + tc.binaryVersion,
			}
			if out, err := cmd.CombinedOutput(); (err == nil) != tc.success {
				t.Fatalf("install: err=%v out=%s", err, out)
			}
			for _, path := range []string{"minao", "actions/claude/action.yml"} {
				if _, err := os.Stat(filepath.Join(cmd.Dir, path)); (err == nil) != tc.extracted {
					t.Errorf("unexpected extraction for %s: %v", path, err)
				}
			}
		})
	}
}

func TestReleaseFloatingMajorTagUpdate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner workflow")
	}
	releaseYML := readParityFile(t, ".github/workflows/release.yml")
	_, step, ok := strings.Cut(releaseYML, "- name: Update floating major tag\n")
	if !ok {
		t.Fatal("missing Update floating major tag step")
	}
	_, script, ok := strings.Cut(step, "run: |\n")
	if !ok {
		t.Fatal("missing Update floating major tag script")
	}

	fixture := t.TempDir()
	ghPath := filepath.Join(fixture, "gh")
	ghStub := `#!/bin/bash
set -eu
log="$ACTION_LOG"
if [[ "${1:-}" != "api" ]]; then
  echo "unexpected gh command: $*" >&2
  exit 1
fi
shift
method="GET"
if [[ "${1:-}" == "--method" ]]; then
  method="$2"
  shift 2
fi
endpoint="${1:-}"
shift
case "${method} ${endpoint}" in
  "GET repos/aresowj/minao/releases")
    printf '%s\n' "$PUBLISHED_TAGS"
    ;;
  "GET repos/aresowj/minao/git/ref/tags/"*)
    [[ "${TAG_EXISTS:-0}" == "1" ]]
    ;;
  "PATCH repos/aresowj/minao/git/refs/tags/"*)
    echo "PATCH ${endpoint} $*" >> "$log"
    ;;
  "POST repos/aresowj/minao/git/refs")
    echo "POST ${endpoint} $*" >> "$log"
    ;;
  *)
    echo "unexpected gh api call: ${method} ${endpoint} $*" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(ghPath, []byte(ghStub), 0755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name          string
		tag           string
		version       string
		publishedTags string
		tagExists     string
		wantAction    string
	}{
		{
			name:          "skips prerelease tag",
			tag:           "v0.2.0-rc.1",
			version:       "0.2.0-rc.1",
			publishedTags: "v0.1.0",
			tagExists:     "1",
			wantAction:    "",
		},
		{
			name:          "skips when newer stable release exists in same major",
			tag:           "v1.2.3",
			version:       "1.2.3",
			publishedTags: "v1.2.3\nv1.2.4",
			tagExists:     "1",
			wantAction:    "",
		},
		{
			name:          "creates floating major tag when missing",
			tag:           "v0.1.0",
			version:       "0.1.0",
			publishedTags: "v0.1.0",
			tagExists:     "0",
			wantAction:    "POST repos/aresowj/minao/git/refs -f ref=refs/tags/v0 -f sha=deadbeef",
		},
		{
			name:          "updates existing floating major tag for highest release",
			tag:           "v1.2.4",
			version:       "1.2.4",
			publishedTags: "v1.2.3\nv1.2.4\nv2.0.0",
			tagExists:     "1",
			wantAction:    "PATCH repos/aresowj/minao/git/refs/tags/v1 -f sha=deadbeef -F force=true",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actionLog := filepath.Join(t.TempDir(), "actions.log")
			cmd := exec.Command("bash", "-c", script)
			cmd.Env = []string{
				"PATH=" + fixture + ":" + os.Getenv("PATH"),
				"GH_TOKEN=test-token",
				"REPO=aresowj/minao",
				"TAG=" + tc.tag,
				"VERSION=" + tc.version,
				"SHA=deadbeef",
				"PUBLISHED_TAGS=" + tc.publishedTags,
				"TAG_EXISTS=" + tc.tagExists,
				"ACTION_LOG=" + actionLog,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("floating major tag update failed: %v: %s", err, out)
			}
			gotBytes, _ := os.ReadFile(actionLog)
			got := strings.TrimSpace(string(gotBytes))
			if got != tc.wantAction {
				t.Fatalf("api action = %q, want %q", got, tc.wantAction)
			}
		})
	}
}
