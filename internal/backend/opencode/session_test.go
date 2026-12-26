package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aresowj/freshayes/internal/review"
	"github.com/aresowj/freshayes/internal/runtime"
)

func TestNewSessionID(t *testing.T) {
	id := NewSessionID("")
	pattern := regexp.MustCompile(`^ses_prreview_[0-9]+_[0-9]+_[0-9a-z]+$`)
	if !pattern.MatchString(id) {
		t.Fatalf("review session id = %q", id)
	}
	doctorID := NewSessionID(DoctorSessionPrefix)
	if !strings.HasPrefix(doctorID, DoctorSessionPrefix) {
		t.Fatalf("doctor session id = %q", doctorID)
	}
	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		generated := NewSessionID(SessionPrefix)
		if seen[generated] {
			t.Fatalf("duplicate session id %q", generated)
		}
		seen[generated] = true
	}
	if got := NewSessionID("bad prefix!/"); strings.ContainsAny(got, " !/") {
		t.Fatalf("unsafe session id = %q", got)
	}
}

func sessionTestEnv(capturePath string, extra ...string) []string {
	env := append(runtime.BaseEnvironment(os.Environ()),
		"FRESHAYES_FAKE_HELPER=auto",
		"FAKE_CAPTURE="+capturePath,
	)
	return append(env, extra...)
}

func TestDeleteSessionBestEffort(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	command := SessionCommand{
		Runner: runtime.Runner{},
		Binary: binary,
		Env:    sessionTestEnv(capturePath),
	}
	if err := DeleteSession(context.Background(), command, "ses_prreview_test_1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	captures := readCaptures(t, capturePath)
	if len(captures) != 1 || captures[0].Kind != "session" {
		t.Fatalf("captures = %#v", captures)
	}
	if got := strings.Join(captures[0].Args, " "); got != "session delete ses_prreview_test_1" {
		t.Fatalf("args = %q", got)
	}

	if err := DeleteSession(context.Background(), command, ""); err != nil {
		t.Fatalf("empty session DeleteSession: %v", err)
	}
	if err := DeleteSession(context.Background(), SessionCommand{}, "ses_prreview_test_1"); err != nil {
		t.Fatalf("missing binary DeleteSession: %v", err)
	}
	if got := len(readCaptures(t, capturePath)); got != 1 {
		t.Fatalf("unexpected session calls = %d", got)
	}
}

func TestDeleteSessionBoundsTimeoutAndHonorsCancellation(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	slow := SessionCommand{
		Runner:  runtime.Runner{},
		Binary:  binary,
		Env:     sessionTestEnv(capturePath, "FAKE_SESSION_SLEEP=1"),
		Timeout: 100 * time.Millisecond,
	}
	started := time.Now()
	err := DeleteSession(context.Background(), slow, "ses_prreview_slow")
	if err == nil || review.ErrorClassOf(err) != review.ClassTimeout {
		t.Fatalf("timeout err = %v class=%q", err, review.ErrorClassOf(err))
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("session delete timeout took %s", elapsed)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	fast := SessionCommand{
		Runner: runtime.Runner{},
		Binary: binary,
		Env:    sessionTestEnv(capturePath),
	}
	err = DeleteSession(canceledCtx, fast, "ses_prreview_canceled")
	if err == nil || review.ErrorClassOf(err) != review.ClassCanceled {
		t.Fatalf("canceled err = %v class=%q", err, review.ErrorClassOf(err))
	}

	// CleanupSession ignores the caller's canceled context by using a fresh background context.
	if err := CleanupSession(fast, "ses_prreview_cleanup"); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	captures := readCaptures(t, capturePath)
	found := false
	for _, capture := range captures {
		if capture.Kind == "session" && strings.Join(capture.Args, " ") == "session delete ses_prreview_cleanup" {
			found = true
		}
	}
	if !found {
		t.Fatalf("cleanup session call missing: %#v", captures)
	}
}

func TestDeleteSessionReturnsErrorForFailedDelete(t *testing.T) {
	capturePath := filepath.Join(t.TempDir(), "captures.jsonl")
	binary := stageTestExecutable(t, filepath.Join(t.TempDir(), "bin"), "opencode")
	command := SessionCommand{
		Runner: runtime.Runner{},
		Binary: binary,
		Env:    sessionTestEnv(capturePath, "FAKE_SESSION_FAIL=1"),
	}
	err := DeleteSession(context.Background(), command, "ses_prreview_fail")
	if err == nil || !errors.Is(err, review.ErrUnavailable) {
		t.Fatalf("failed delete err = %v", err)
	}
}
