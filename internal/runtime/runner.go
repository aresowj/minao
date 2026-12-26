// Package runtime provides isolated process execution and local tool
// discovery. It is a leaf adapter layer: it depends only on the review error
// contracts and the standard library, and never invokes a review provider.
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
	"strings"
	"sync"
	"time"

	"github.com/aresowj/freshayes/internal/review"
)

const (
	// DefaultTimeout bounds a child process when neither the caller's context
	// nor Command.Timeout provides an earlier deadline.
	DefaultTimeout = 15 * time.Minute
	// DefaultMaxOutputBytes bounds each captured stream independently.
	DefaultMaxOutputBytes int64 = 1 << 20 // 1 MiB
	// killWait bounds how long cancellation waits for a killed process tree
	// and its output pipes before returning partial evidence.
	killWait = 5 * time.Second
)

// Command describes one argv-only process launch. No shell is involved, so
// paths and arguments containing spaces stay intact.
type Command struct {
	// Path is an absolute or relative executable path, or a bare binary name
	// resolved through Env's PATH (with WSL interop directories skipped).
	Path string
	Args []string
	// Dir is the child working directory.
	Dir string
	// Env is the complete child environment. A nil Env uses BaseEnvironment:
	// a minimal allowlist that forwards no credentials or profile state.
	Env []string
	// Stdin is optional child input; nil reads from the null device.
	Stdin io.Reader
	// Timeout bounds execution in addition to ctx deadlines. Zero uses the
	// runner default (DefaultTimeout).
	Timeout time.Duration
	// MaxStdoutBytes and MaxStderrBytes cap each stream independently. Zero
	// uses the runner default, then DefaultMaxOutputBytes.
	MaxStdoutBytes int64
	MaxStderrBytes int64
}

// Result is the bounded, separated output of one process execution. Output is
// returned as evidence; callers must redact it before logging or publishing.
type Result struct {
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	ExitCode        int
	Duration        time.Duration
	TimedOut        bool
	Canceled        bool
}

// Success reports whether the process exited cleanly without cancellation or
// output truncation. Truncated output stays visible separately in Result for
// callers that accept partial evidence.
func (r Result) Success() bool {
	return r.ExitCode == 0 && !r.TimedOut && !r.Canceled && !r.StdoutTruncated && !r.StderrTruncated
}

// ExitError reports a launched process that exited with a non-zero status.
type ExitError struct {
	ExitCode int
	Err      error
}

// Error implements error.
func (e *ExitError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil {
		return fmt.Sprintf("runtime: process exited with code %d: %v", e.ExitCode, e.Err)
	}
	return fmt.Sprintf("runtime: process exited with code %d", e.ExitCode)
}

// Unwrap exposes the underlying exec error.
func (e *ExitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Runner executes commands with bounded output and process-tree cleanup. The
// zero value is usable.
type Runner struct {
	// DefaultTimeout applies when Command.Timeout is zero. Zero uses
	// DefaultTimeout.
	DefaultTimeout time.Duration
	// MaxStdoutBytes and MaxStderrBytes apply when the command leaves a limit
	// at zero. Zero uses DefaultMaxOutputBytes.
	MaxStdoutBytes int64
	MaxStderrBytes int64
}

// Run starts spec and waits for it, honoring ctx deadlines and cancellation.
// On timeout or cancellation the entire child process tree is terminated.
// Non-zero exits return an *ExitError wrapped with review.ClassUnavailable;
// timeouts and cancellations wrap review.ErrTimeout / review.ErrCanceled along
// with context.DeadlineExceeded / context.Canceled.
func (r Runner) Run(ctx context.Context, spec Command) (Result, error) {
	const op = "Runner.Run"
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(spec.Path) == "" {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("command path is required"))
	}
	if spec.Timeout < 0 {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("timeout must not be negative"))
	}
	if spec.MaxStdoutBytes < 0 || spec.MaxStderrBytes < 0 {
		return Result{}, review.WrapError(review.ClassInvalidRequest, op, errors.New("output limits must not be negative"))
	}
	if err := ctx.Err(); err != nil {
		return resultForContext(err), wrapContextError(op, err)
	}

	timeout := spec.Timeout
	if timeout == 0 {
		timeout = r.DefaultTimeout
		if timeout == 0 {
			timeout = DefaultTimeout
		}
	}
	runCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	env := spec.Env
	if env == nil {
		env = BaseEnvironment(os.Environ())
	}
	path, err := resolveCommandPath(spec.Path, spec.Dir, env)
	if err != nil {
		return Result{}, review.WrapError(review.ClassUnavailable, op, err)
	}

	stdoutLimit := spec.MaxStdoutBytes
	if stdoutLimit == 0 {
		stdoutLimit = r.MaxStdoutBytes
		if stdoutLimit == 0 {
			stdoutLimit = DefaultMaxOutputBytes
		}
	}
	stderrLimit := spec.MaxStderrBytes
	if stderrLimit == 0 {
		stderrLimit = r.MaxStderrBytes
		if stderrLimit == 0 {
			stderrLimit = DefaultMaxOutputBytes
		}
	}

	cmd := exec.Command(path, spec.Args...)
	cmd.Dir = spec.Dir
	cmd.Env = env
	cmd.Stdin = spec.Stdin
	cmd.WaitDelay = killWait
	configureProcess(cmd)

	stdout := newCappedBuffer(stdoutLimit)
	stderr := newCappedBuffer(stderrLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	started := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{Duration: time.Since(started)}, review.WrapError(review.ClassUnavailable, op, err)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	var waitErr error
	var timedOut, canceled bool
	select {
	case waitErr = <-waitCh:
	case <-runCtx.Done():
		cause := runCtx.Err()
		if errors.Is(cause, context.DeadlineExceeded) {
			timedOut = true
		} else {
			canceled = true
		}
		_ = terminateProcessTree(cmd.Process.Pid)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case waitErr = <-waitCh:
		case <-time.After(killWait):
		}
	}

	result := Result{
		Stdout:          stdout.Bytes(),
		Stderr:          stderr.Bytes(),
		StdoutTruncated: stdout.Truncated(),
		StderrTruncated: stderr.Truncated(),
		ExitCode:        -1,
		Duration:        time.Since(started),
		TimedOut:        timedOut,
		Canceled:        canceled,
	}
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
	}

	if timedOut {
		return result, wrapContextError(op, context.DeadlineExceeded)
	}
	if canceled {
		return result, wrapContextError(op, context.Canceled)
	}
	if waitErr != nil {
		code := result.ExitCode
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() >= 0 {
			code = exitErr.ExitCode()
			result.ExitCode = code
		}
		return result, review.WrapError(review.ClassUnavailable, op, &ExitError{ExitCode: code, Err: waitErr})
	}
	result.ExitCode = 0
	return result, nil
}

func resultForContext(err error) Result {
	result := Result{ExitCode: -1}
	if errors.Is(err, context.DeadlineExceeded) {
		result.TimedOut = true
	} else if errors.Is(err, context.Canceled) {
		result.Canceled = true
	}
	return result
}

func wrapContextError(op string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return review.WrapError(review.ClassTimeout, op, context.DeadlineExceeded)
	}
	return review.WrapError(review.ClassCanceled, op, context.Canceled)
}

func resolveCommandPath(name, dir string, env []string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("command path is required")
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		candidate := name
		if !filepath.IsAbs(candidate) {
			if dir != "" {
				candidate = filepath.Join(dir, candidate)
			}
			if abs, err := filepath.Abs(candidate); err == nil {
				candidate = abs
			}
		}
		if !isExecutableFile(candidate) {
			return "", fmt.Errorf("command %q is not executable", candidate)
		}
		return candidate, nil
	}
	pathEnv, ok := lookupEnvValue(env, "PATH")
	if !ok || pathEnv == "" {
		return "", fmt.Errorf("%w: %s (PATH is not set)", ErrNotFound, name)
	}
	return ResolveNativeBinary(name, pathEnv)
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func newCappedBuffer(limit int64) *cappedBuffer {
	return &cappedBuffer{limit: limit}
}

// Write accepts every byte so the child's pipe keeps draining, but stores only
// up to limit bytes and records whether anything beyond the limit arrived.
func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.limit < 0 {
		b.truncated = b.truncated || n > 0
		return n, nil
	}
	remaining := b.limit - int64(b.buf.Len())
	if remaining <= 0 {
		if n > 0 {
			b.truncated = true
		}
		return n, nil
	}
	if int64(n) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		b.truncated = true
		return n, nil
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *cappedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *cappedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}
