package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/aresowj/freshayes/internal/review"
	"github.com/aresowj/freshayes/internal/runtime"
)

const (
	// SessionPrefix prefixes per-run review session IDs.
	SessionPrefix = "ses_prreview_"
	// DoctorSessionPrefix prefixes per-probe doctor session IDs.
	DoctorSessionPrefix = "ses_prreview_doctor_"
	// DefaultSessionDeleteTimeout bounds best-effort session cleanup.
	DefaultSessionDeleteTimeout = 15 * time.Second

	sessionDeleteOutputLimit int64 = 4096
)

var sessionCounter atomic.Uint64

// NewSessionID returns a unique session ID with the given prefix, or
// SessionPrefix when prefix is empty.
func NewSessionID(prefix string) string {
	if prefix == "" {
		prefix = SessionPrefix
	}
	safePrefix := make([]byte, 0, len(prefix))
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			safePrefix = append(safePrefix, c)
		}
	}
	if len(safePrefix) == 0 {
		safePrefix = []byte(SessionPrefix)
	}
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		counter := sessionCounter.Add(1)
		return fmt.Sprintf("%s%d_%d_%d", safePrefix, time.Now().Unix(), os.Getpid(), counter)
	}
	return fmt.Sprintf("%s%d_%d_%s", safePrefix, time.Now().Unix(), os.Getpid(), hex.EncodeToString(random))
}

// SessionCommand describes the binary and environment used for OpenCode
// session cleanup. Cleanup never needs model credentials, but reusing the
// isolated run environment keeps state out of the runner profile.
type SessionCommand struct {
	Runner  runtime.Runner
	Binary  string
	Dir     string
	Env     []string
	Timeout time.Duration
}

// DeleteSession removes one OpenCode session, bounded by Timeout (15 seconds
// by default). Callers treat cleanup as best-effort and never fail a review
// because session deletion failed.
func DeleteSession(ctx context.Context, command SessionCommand, sessionID string) error {
	const op = "opencode.DeleteSession"
	if sessionID == "" || command.Binary == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := command.Timeout
	if timeout <= 0 {
		timeout = DefaultSessionDeleteTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	_, err := command.Runner.Run(runCtx, runtime.Command{
		Path:           command.Binary,
		Args:           []string{"session", "delete", sessionID},
		Dir:            command.Dir,
		Env:            command.Env,
		Timeout:        timeout,
		MaxStdoutBytes: sessionDeleteOutputLimit,
		MaxStderrBytes: sessionDeleteOutputLimit,
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || review.ErrorClassOf(err) == review.ClassTimeout {
		return review.WrapError(review.ClassTimeout, op, err)
	}
	if errors.Is(err, context.Canceled) || review.ErrorClassOf(err) == review.ClassCanceled {
		return review.WrapError(review.ClassCanceled, op, err)
	}
	return review.WrapError(review.ClassUnavailable, op, err)
}

// CleanupSession runs DeleteSession with a fresh background context so an
// already-canceled review context cannot prevent best-effort cleanup.
func CleanupSession(command SessionCommand, sessionID string) error {
	if sessionID == "" || command.Binary == "" {
		return nil
	}
	timeout := command.Timeout
	if timeout <= 0 {
		timeout = DefaultSessionDeleteTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return DeleteSession(ctx, command, sessionID)
}
