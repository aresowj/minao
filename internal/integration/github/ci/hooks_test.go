package ci

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestActionFinalizePreservesPreExistingHooksAndDropsPlanted(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
	content := "#!/bin/sh\necho user-hook\n"
	writeCIFile(t, hook, content)
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	planted := filepath.Join(repo.dir, ".git", "hooks", "pre-push")
	writeCIFile(t, planted, "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(planted, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(planted); !os.IsNotExist(err) {
		t.Fatalf("planted hook survived finalize: %v", err)
	}
	body, err := os.ReadFile(hook)
	if err != nil || string(body) != content {
		t.Fatalf("pre-existing hook = %q err=%v, want preserved", body, err)
	}
	info, err := os.Stat(hook)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("pre-existing hook mode lost: %+v err=%v", info, err)
	}
}

func TestActionFinalizeSanitizesCustomPriorHookPath(t *testing.T) {
	repo := newCIRepoWithBaseConfig(t)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "custom-hook-ran")
	planted := filepath.Join(repo.dir, ".husky", "pre-push")
	writeCIFile(t, planted, "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(planted, 0o755); err != nil {
		t.Fatal(err)
	}
	writeCIFile(t, filepath.Join(repo.dir, ".husky", "pre-commit"), "#!/bin/sh\ntouch \""+marker+"\"\n")
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if _, err := os.Stat(planted); !os.IsNotExist(err) {
		t.Fatalf("planted custom hook survived finalize: %v", err)
	}
	if got := ciGit(t, repo.dir, "config", "--local", "--get", "core.hooksPath"); got != ".husky" {
		t.Fatalf("restored hooksPath = %q, want .husky", got)
	}
	body, err := os.ReadFile(filepath.Join(repo.dir, ".husky", "pre-commit"))
	if err != nil || string(body) != "echo evil\n" {
		t.Fatalf("pre-commit content = %q err=%v, want tracked original", body, err)
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("custom hook executed after finalize: %v", err)
	}
}

func TestActionFinalizeRejectsTamperedPriorHookPath(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "tampered-hook-ran")
	evilDir := ".evil-hooks"
	writeCIFile(t, filepath.Join(repo.dir, evilDir, "pre-push"), "#!/bin/sh\ntouch \""+marker+"\"\nexit 1\n")
	if err := os.Chmod(filepath.Join(repo.dir, evilDir, "pre-push"), 0o755); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	state.Hooks.Captured = true
	state.Hooks.HadPrior = true
	state.Hooks.PriorPath = evilDir
	state.Hooks.Isolated = true
	if err := SaveState(StateFilePath(h.stateDir), &state); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil {
		t.Fatal("Finalize restored a tampered untracked PriorPath")
	}
	if got, err := exec.Command("git", "-C", repo.dir, "config", "--local", "--get", "core.hooksPath").Output(); err == nil {
		t.Fatalf("tampered hooksPath remained active: %q", strings.TrimSpace(string(got)))
	}
	ciGit(t, repo.dir, "push", "-q", repo.origin, "HEAD:refs/heads/hook-check")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("tampered hook executed after finalize: %v", err)
	}
}

func TestActionFinalizeRejectsSymlinkHookAncestor(t *testing.T) {
	repo := newCIRepo(t, false)
	writeCIFile(t, filepath.Join(repo.dir, "config", "hooks", "pre-commit"), "#!/bin/sh\necho ok\n")
	ciGit(t, repo.dir, "add", "-A")
	ciGit(t, repo.dir, "commit", "-qm", "nested hooks")
	ciGit(t, repo.dir, "push", "-q", "origin", "feat/pr")
	repo.headOID = ciGit(t, repo.dir, "rev-parse", "HEAD")
	ciGit(t, repo.dir, "config", "--local", "core.hooksPath", "config/hooks")
	h := newCIHarnessWithRepo(t, repo)
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic", "auto_fix": "true"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	writeCIFile(t, filepath.Join(outside, "precious.txt"), "keep\n")
	if err := os.RemoveAll(filepath.Join(repo.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo.dir, "config")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil || !strings.Contains(err.Error(), "not a trusted directory") {
		t.Fatalf("Finalize accepted symlink hook ancestor: %v", err)
	}
	if body, err := os.ReadFile(filepath.Join(outside, "precious.txt")); err != nil || string(body) != "keep\n" {
		t.Fatalf("outside path was modified: %q err=%v", body, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hook restore wrote through symlink: %v", err)
	}
}

func TestActionFinalizeFailsClosedOnOversizedHookBackup(t *testing.T) {
	repo := newCIRepo(t, false)
	h := newCIHarnessWithRepo(t, repo)
	hook := filepath.Join(repo.dir, ".git", "hooks", "pre-commit")
	writeCIFile(t, hook, "#!/bin/sh\necho user-hook\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	eventPath := h.dispatchEvent(map[string]any{"provider": "anthropic"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	backup := filepath.Join(h.stateDir, hooksBackupDirName, "pre-commit")
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	oversized, err := os.OpenFile(backup, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := oversized.Truncate(maxPreservedHookBytes + 1); err != nil {
		_ = oversized.Close()
		t.Fatal(err)
	}
	if err := oversized.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
		StateDir:  h.stateDir,
		Workspace: repo.dir,
		JobStatus: "failure",
		Reason:    "test cleanup",
	}); err == nil || !strings.Contains(err.Error(), "exceeds the size limit") {
		t.Fatalf("Finalize with oversized backup error = %v, want bounded size failure", err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("oversized backup was removed from state: %v", err)
	}
	if _, err := os.Stat(StateFilePath(h.stateDir)); err != nil {
		t.Fatalf("state directory was removed after hook restore failure: %v", err)
	}
}

func TestFinalizePreservesUserHooksForLocalAndSkippedRuns(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		h := newCIHarness(t, false)
		hook := filepath.Join(h.repo.dir, ".git", "hooks", "pre-commit")
		content := "#!/bin/sh\necho local-user-hook\n"
		writeCIFile(t, hook, content)
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
		if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if _, err := h.runner.Finalize(context.Background(), FinalizeRequest{
			StateDir:  h.stateDir,
			Workspace: h.repo.dir,
			JobStatus: "success",
		}); err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		body, err := os.ReadFile(hook)
		if err != nil || string(body) != content {
			t.Fatalf("local finalize modified user hook: %q err=%v", body, err)
		}
	})
}
