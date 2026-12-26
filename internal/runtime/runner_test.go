package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aresowj/freshayes/internal/review"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	args := os.Args
	mode := ""
	var rest []string
	for i, arg := range args {
		if arg == "--" && i+1 < len(args) {
			mode = args[i+1]
			if i+2 < len(args) {
				rest = args[i+2:]
			}
			break
		}
	}
	switch mode {
	case "echo":
		fmt.Fprintln(os.Stdout, "stdout:"+strings.Join(rest, "|"))
		fmt.Fprintln(os.Stderr, "stderr:err")
		os.Exit(0)
	case "env":
		if len(rest) > 0 {
			fmt.Fprint(os.Stdout, os.Getenv(rest[0]))
		}
		os.Exit(0)
	case "cwd":
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Fprint(os.Stdout, wd)
		os.Exit(0)
	case "stdin":
		data, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	case "exit":
		code := 1
		if len(rest) > 0 {
			code, _ = strconv.Atoi(rest[0])
		}
		fmt.Fprintln(os.Stderr, "failing")
		os.Exit(code)
	case "huge":
		n := 8192
		if len(rest) > 0 {
			n, _ = strconv.Atoi(rest[0])
		}
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("o"), n))
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("e"), n))
		os.Exit(0)
	case "sleep":
		if len(rest) > 0 {
			_ = os.WriteFile(rest[0], []byte(strconv.Itoa(os.Getpid())), 0o600)
		}
		fmt.Fprintln(os.Stdout, "ready")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "tree":
		if len(rest) >= 2 {
			_ = os.WriteFile(rest[0], []byte(strconv.Itoa(os.Getpid())), 0o600)
			exe, err := os.Executable()
			if err == nil {
				child := exec.Command(exe, "-test.run=^TestHelperProcess$", "--", "sleep", rest[1])
				child.Env = os.Environ()
				_ = child.Start()
			}
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	default:
		os.Exit(90)
	}
}

func helperExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func helperEnv(extra ...string) []string {
	env := append(BaseEnvironment(os.Environ()), "GO_WANT_HELPER_PROCESS=1")
	env = append(env, extra...)
	return env
}

func helperCommand(t *testing.T, mode string, args ...string) Command {
	t.Helper()
	full := []string{"-test.run=^TestHelperProcess$", "--", mode}
	full = append(full, args...)
	return Command{Path: helperExe(t), Args: full, Env: helperEnv()}
}

func stageExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
		name += ".exe"
	}
	target := filepath.Join(dir, name)
	src := helperExe(t)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(src, target); err == nil {
			return target
		}
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read helper exe: %v", err)
	}
	if err := os.WriteFile(target, data, 0o755); err != nil {
		t.Fatalf("write staged exe: %v", err)
	}
	return target
}

func TestRunnerSeparatesStreamsAndPreservesArgs(t *testing.T) {
	dir := t.TempDir()
	spec := helperCommand(t, "echo", "hello world", "second")
	spec.Dir = dir
	spec.Env = helperEnv("HELPER_VALUE=value with spaces")
	spec.Stdin = strings.NewReader("input")

	result, err := (Runner{}).Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run: %v (stderr=%s)", err, result.Stderr)
	}
	if got, want := strings.TrimSpace(string(result.Stdout)), "stdout:hello world|second"; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	if got, want := strings.TrimSpace(string(result.Stderr)), "stderr:err"; got != want {
		t.Fatalf("stderr = %q, want %q", got, want)
	}
	if !result.Success() || result.ExitCode != 0 || result.TimedOut || result.Canceled {
		t.Fatalf("unexpected result flags: %+v", result)
	}

	envSpec := helperCommand(t, "env", "HELPER_VALUE")
	envSpec.Env = helperEnv("HELPER_VALUE=value with spaces")
	envResult, err := (Runner{}).Run(context.Background(), envSpec)
	if err != nil {
		t.Fatalf("env Run: %v", err)
	}
	if got := string(envResult.Stdout); got != "value with spaces" {
		t.Fatalf("env value = %q", got)
	}

	cwdSpec := helperCommand(t, "cwd")
	cwdSpec.Dir = dir
	cwdResult, err := (Runner{}).Run(context.Background(), cwdSpec)
	if err != nil {
		t.Fatalf("cwd Run: %v", err)
	}
	gotCwd := strings.TrimSpace(string(cwdResult.Stdout))
	wantCwd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	if gotCwd, err = filepath.EvalSymlinks(gotCwd); err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", gotCwd, err)
	}
	if !samePath(gotCwd, wantCwd) {
		t.Fatalf("cwd = %q, want %q", gotCwd, wantCwd)
	}

	// Paths containing spaces must work without any shell.
	spaceDir := filepath.Join(t.TempDir(), "bin with space")
	staged := stageExecutable(t, spaceDir, "fake-child")
	spec = Command{
		Path: staged,
		Args: []string{"-test.run=^TestHelperProcess$", "--", "echo", "spaced"},
		Env:  helperEnv(),
	}
	result, err = (Runner{}).Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("spaced path Run: %v", err)
	}
	if !strings.Contains(string(result.Stdout), "stdout:spaced") {
		t.Fatalf("spaced path stdout = %q", result.Stdout)
	}

	stdinResult, err := (Runner{}).Run(context.Background(), Command{
		Path:  helperExe(t),
		Args:  []string{"-test.run=^TestHelperProcess$", "--", "stdin"},
		Env:   helperEnv(),
		Stdin: strings.NewReader("stdin-data"),
	})
	if err != nil {
		t.Fatalf("stdin Run: %v", err)
	}
	if got := string(stdinResult.Stdout); got != "stdin-data" {
		t.Fatalf("stdin output = %q", got)
	}
}

func TestRunnerBoundsStdoutAndStderrSeparately(t *testing.T) {
	spec := helperCommand(t, "huge", "8192")
	spec.MaxStdoutBytes = 128
	spec.MaxStderrBytes = 64
	result, err := (Runner{}).Run(context.Background(), spec)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result.Stdout) != 128 || !result.StdoutTruncated {
		t.Fatalf("stdout len=%d truncated=%v", len(result.Stdout), result.StdoutTruncated)
	}
	if len(result.Stderr) != 64 || !result.StderrTruncated {
		t.Fatalf("stderr len=%d truncated=%v", len(result.Stderr), result.StderrTruncated)
	}
	if string(result.Stdout) != strings.Repeat("o", 128) {
		t.Fatalf("stdout mixed stream: %q", result.Stdout[:10])
	}
	if string(result.Stderr) != strings.Repeat("e", 64) {
		t.Fatalf("stderr mixed stream: %q", result.Stderr[:10])
	}
	if result.Success() {
		t.Fatal("truncated result must not report unqualified success")
	}
}

func TestRunnerNonZeroExit(t *testing.T) {
	result, err := (Runner{}).Run(context.Background(), helperCommand(t, "exit", "7"))
	if err == nil {
		t.Fatal("expected error for non-zero exit")
	}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 7 {
		t.Fatalf("expected ExitError code 7, got %v", err)
	}
	if !errors.Is(err, review.ErrUnavailable) {
		t.Fatalf("expected unavailable class, got %v", err)
	}
	if review.ErrorClassOf(err) != review.ClassUnavailable {
		t.Fatalf("class = %q", review.ErrorClassOf(err))
	}
	if result.ExitCode != 7 || !strings.Contains(string(result.Stderr), "failing") {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestRunnerTimeoutReturnsClassifiedError(t *testing.T) {
	spec := helperCommand(t, "sleep")
	spec.Timeout = 200 * time.Millisecond
	result, err := (Runner{}).Run(context.Background(), spec)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, review.ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout error classification: %v", err)
	}
	if review.ErrorClassOf(err) != review.ClassTimeout {
		t.Fatalf("class = %q", review.ErrorClassOf(err))
	}
	if !result.TimedOut || result.Canceled {
		t.Fatalf("flags: timedOut=%v canceled=%v", result.TimedOut, result.Canceled)
	}
	if result.Duration > 5*time.Second {
		t.Fatalf("timeout took too long: %v", result.Duration)
	}
}

func TestRunnerCancellationKillsProcessTreeAndCleansEnvironment(t *testing.T) {
	pidDir := t.TempDir()
	ownPidFile := filepath.Join(pidDir, "child.pid")
	grandchildPidFile := filepath.Join(pidDir, "grandchild.pid")
	spec := helperCommand(t, "tree", ownPidFile, grandchildPidFile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan runOutcome, 1)
	go func() {
		res, err := (Runner{}).Run(ctx, spec)
		resultCh <- runOutcome{result: res, err: err}
	}()

	childPID := waitForPIDFile(t, ownPidFile)
	grandchildPID := waitForPIDFile(t, grandchildPidFile)
	cancel()

	var outcome runOutcome
	select {
	case outcome = <-resultCh:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if outcome.err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(outcome.err, review.ErrCanceled) || !errors.Is(outcome.err, context.Canceled) {
		t.Fatalf("cancel error classification: %v", outcome.err)
	}
	if review.ErrorClassOf(outcome.err) != review.ClassCanceled {
		t.Fatalf("class = %q", review.ErrorClassOf(outcome.err))
	}
	if !outcome.result.Canceled || outcome.result.TimedOut {
		t.Fatalf("flags: canceled=%v timedOut=%v", outcome.result.Canceled, outcome.result.TimedOut)
	}
	if runtime.GOOS != "windows" {
		waitForProcessExit(t, childPID)
		waitForProcessExit(t, grandchildPID)
	}

	// A launch failure must still leave the caller's private root removable.
	parent := t.TempDir()
	env, err := BuildEnvironment(EnvironmentOptions{TempParent: parent, Source: []string{"PATH=" + os.Getenv("PATH")}})
	if err != nil {
		t.Fatalf("BuildEnvironment: %v", err)
	}
	rootPath := env.RootPath()
	_, launchErr := (Runner{}).Run(context.Background(), Command{
		Path: filepath.Join(t.TempDir(), "does-not-exist"),
		Env:  env.Env(),
	})
	if launchErr == nil {
		t.Fatal("expected launch failure")
	}
	if review.ErrorClassOf(launchErr) != review.ClassUnavailable {
		t.Fatalf("launch error class = %q (%v)", review.ErrorClassOf(launchErr), launchErr)
	}
	if err := env.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(rootPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private root still exists after close: %v", err)
	}
}

type runOutcome struct {
	result Result
	err    error
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
			if convErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pid file %s was not written", path)
	return 0
}

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.GOOS == "linux" {
			if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
				fields := strings.Fields(string(stat))
				if len(fields) > 2 && fields[2] == "Z" {
					return
				}
			}
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			return
		}
		signalErr := proc.Signal(syscall.Signal(0))
		if signalErr != nil && !errors.Is(signalErr, os.ErrPermission) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d is still alive after cancellation", pid)
}
