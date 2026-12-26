//go:build windows

package runtime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// configureProcess creates the child in its own process group so a later
// taskkill /T can terminate the whole tree without touching the runner.
func configureProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
	cmd.SysProcAttr.HideWindow = true
}

// terminateProcessTree uses taskkill /T /F to stop the child and descendants,
// falling back to terminating the direct child if taskkill is unavailable.
func terminateProcessTree(pid int) error {
	if pid <= 0 {
		return nil
	}
	taskkill := "taskkill"
	if root := os.Getenv("SystemRoot"); root != "" {
		candidate := filepath.Join(root, "System32", "taskkill.exe")
		if _, err := os.Stat(candidate); err == nil {
			taskkill = candidate
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), killWait)
	defer cancel()
	err := exec.CommandContext(ctx, taskkill, "/PID", strconv.Itoa(pid), "/T", "/F").Run()
	if err == nil {
		return nil
	}
	proc, findErr := os.FindProcess(pid)
	if findErr != nil {
		return err
	}
	if killErr := proc.Kill(); killErr != nil {
		return errors.Join(err, killErr)
	}
	return nil
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return true
}
