package ci

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/policy"
	"github.com/aresowj/freshayes/internal/review"
)

const stateTestHead = "2222222222222222222222222222222222222222"
const stateTestBase = "1111111111111111111111111111111111111111"

func sampleState(t *testing.T, stateDir string) PhaseState {
	t.Helper()
	root := t.TempDir()
	return PhaseState{
		Version:        StateVersion,
		Phase:          PhasePrepared,
		Repository:     "example/freshayes",
		PRNumber:       42,
		Trigger:        "manual",
		EventName:      "workflow_dispatch",
		Title:          "Synthetic PR",
		HeadSHA:        stateTestHead,
		BaseSHA:        stateTestBase,
		HeadRef:        "feat/pr",
		BaseRef:        "main",
		HeadRepository: "example/freshayes",
		TrustedHead:    true,
		CheckoutRef:    stateTestHead,
		Provider:       "deepseek",
		Harness:        "opencode",
		Model:          "deepseek/deepseek-flash",
		Effort:         "default",
		AuthMode:       AuthModeLocal,
		FixGrant:       policy.FixGrant{AllowFix: false},
		Scope: ScopeState{
			Mode:    "full",
			BaseSHA: stateTestBase,
			HeadSHA: stateTestHead,
		},
		Request: review.ReviewRequest{
			ID:           "freshayes-pr-42-222222222222",
			Repository:   "example/freshayes",
			Subject:      "pull request #42",
			Title:        "Synthetic PR",
			Instructions: "Review pull request #42.",
		},
		TrustedRoot: filepath.Join(root, "trusted"),
		PolicyRoot:  filepath.Join(root, "policy"),
		Workspace:   filepath.Join(root, "workspace"),
	}
}

func TestStateRoundTripStrictDecodeAndTamperDetection(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureStateDir(dir); err != nil {
		t.Fatalf("EnsureStateDir: %v", err)
	}
	path := StateFilePath(dir)
	state := sampleState(t, dir)
	if err := SaveState(path, &state); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %o, want 600", info.Mode().Perm())
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if loaded.Version != StateVersion || loaded.Provider != "deepseek" || loaded.HeadSHA != stateTestHead {
		t.Fatalf("loaded state = %+v", loaded)
	}
	if loaded.Integrity == "" {
		t.Fatal("state has empty integrity checksum")
	}

	// Tampering a JSON field without updating the checksum is rejected.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), `"model": "deepseek/deepseek-flash"`, `"model": "example/tampered"`, 1)
	if tampered == string(data) {
		t.Fatal("test failed to modify model field")
	}
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); !errors.Is(err, ErrStateTampered) {
		t.Fatalf("LoadState tampered error = %v, want ErrStateTampered", err)
	}

	// Unknown fields (including credential-shaped ones) are rejected strictly.
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `"provider": "deepseek",`, `"provider": "deepseek", "credentials": "canary",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(path); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("LoadState with unknown field = %v", err)
	}

	// Out-of-range permissions are rejected on POSIX systems.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadState(path); err == nil {
			t.Fatal("LoadState accepted group/world-readable state")
		}
	}

	// Symlink state paths are rejected.
	link := filepath.Join(t.TempDir(), "state-link.json")
	if err := os.WriteFile(filepath.Join(filepath.Dir(link), "real.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(filepath.Dir(link), "real.json"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(link); err == nil {
		t.Fatal("LoadState accepted a symlink state file")
	}
}

func TestStateVersionAndSecretGuard(t *testing.T) {
	dir := t.TempDir()
	path := StateFilePath(dir)
	state := sampleState(t, dir)
	state.Integrity = "not-a-real-checksum"
	// SaveState recomputes a valid checksum and enforces version.
	if err := SaveState(path, &state); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	data, _ := os.ReadFile(path)
	var parsed PhaseState
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Integrity == "" || parsed.Integrity == "not-a-real-checksum" {
		t.Fatalf("integrity = %q", parsed.Integrity)
	}
	if err := validateStateHasNoSecrets(&state, []string{"super-secret-canary"}); err != nil {
		t.Fatalf("unexpected guard failure without secret: %v", err)
	}
	state.Title = "leaked super-secret-canary"
	if err := validateStateHasNoSecrets(&state, []string{"super-secret-canary"}); err == nil {
		t.Fatal("secret guard accepted a secret value in state")
	}
}

func TestEnsureStateDirRejectsSymlinkAndBroadPermissions(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "state-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(link); err == nil {
		t.Fatal("EnsureStateDir accepted symlink")
	}
	plain := filepath.Join(root, "state")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(plain); err != nil {
		t.Fatalf("EnsureStateDir broad perms: %v", err)
	}
	info, err := os.Stat(plain)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("private dir mode = %o, want 700", info.Mode().Perm())
	}
}

func TestStateSHA256RoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	path := StateFilePath(dir)
	state := sampleState(t, dir)
	state.HeadSHA = strings.Repeat("2", 64)
	state.BaseSHA = strings.Repeat("1", 64)
	state.CheckoutRef = state.HeadSHA
	state.Scope.HeadSHA = state.HeadSHA
	state.Scope.BaseSHA = state.BaseSHA
	state.Scope.LastReviewedSHA = strings.Repeat("a", 64)
	if err := SaveState(path, &state); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.HeadSHA != state.HeadSHA || loaded.BaseSHA != state.BaseSHA || loaded.Scope != state.Scope {
		t.Fatalf("commit IDs changed during round trip: %+v", loaded.Scope)
	}
	state.Scope.LastReviewedSHA = state.Scope.LastReviewedSHA[:63]
	if err := SaveState(path, &state); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("truncated scope ID: got %v, want ErrStateInvalid", err)
	}
}
