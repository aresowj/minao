package publish

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aresowj/freshayes/internal/integration/github/intake"
	"github.com/aresowj/freshayes/internal/review"
)

const testHeadSHA = "3333333333333333333333333333333333333333"

func newPublishTestClient(t *testing.T, server *httptest.Server, maxAttempts int) *intake.Client {
	t.Helper()
	client, err := intake.NewClient(intake.ClientOptions{
		BaseURL:        server.URL,
		Token:          "test-token",
		MaxAttempts:    maxAttempts,
		RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func decodeBodyField(t *testing.T, raw []byte) string {
	t.Helper()
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode body payload %q: %v", raw, err)
	}
	return payload.Body
}

func bodyFieldForHandler(raw []byte) string {
	var payload struct {
		Body string `json:"body"`
	}
	_ = json.Unmarshal(raw, &payload)
	return payload.Body
}

func TestRenderStatusLifecycleAndVerdictLine(t *testing.T) {
	meta := RunMetadata{
		Provider:       "deepseek",
		Harness:        "opencode",
		Model:          "deepseek-v4.1-flash",
		Effort:         "high",
		WorkflowRunURL: "https://github.com/example/freshayes/actions/runs/1",
	}
	cases := []struct {
		name     string
		report   StatusReport
		contains []string
		excludes []string
	}{
		{
			name:   "in progress",
			report: StatusReport{Kind: StatusInProgress, Metadata: meta},
			contains: []string{
				"🤖 **AI PR Review in progress...**",
				"- **Provider / Harness / Model / Effort:** `deepseek` / `opencode` / `deepseek-v4.1-flash` / `high`",
				"- **Workflow Run:** https://github.com/example/freshayes/actions/runs/1",
				"_This comment tracks run status; completed findings will be submitted as a PR review._",
			},
		},
		{
			name: "completed fallback with retained verdict",
			report: StatusReport{
				Kind:           StatusCompleted,
				Metadata:       meta,
				Verdict:        "REQUEST_CHANGES",
				SubmittedEvent: "COMMENT",
				Dismissed:      2,
			},
			contains: []string{
				"✅ **AI PR Review Completed**",
				"- **Review verdict:** REQUEST_CHANGES",
				"- **Submitted review event:** COMMENT (GitHub did not accept REQUEST_CHANGES).",
				"- **Previous AI verdict:** Cleared 2 stale changes-requested review(s).",
			},
		},
		{
			name: "completed dismissal failure",
			report: StatusReport{
				Kind:            StatusCompleted,
				Verdict:         "COMMENT",
				SubmittedEvent:  "COMMENT",
				DismissalFailed: true,
			},
			contains: []string{
				"- **Review verdict:** COMMENT",
				"Could not clear stale changes-requested reviews; manual dismissal may be required.",
			},
			excludes: []string{"Cleared 0"},
		},
		{
			name: "submit failed retains verdict",
			report: StatusReport{
				Kind:           StatusSubmitFailed,
				Metadata:       meta,
				Verdict:        "REQUEST_CHANGES",
				SubmittedEvent: "COMMENT",
				Reason:         "PR head moved",
			},
			contains: []string{
				"❌ **AI PR Review Failed to Submit**",
				"- The review ran successfully, but GitHub did not accept the PR review.",
				"- **Review verdict:** REQUEST_CHANGES",
				"- **Submitted review event:** COMMENT (submission failed)",
				"- **Reason:** PR head moved",
				"- **Workflow Run:** https://github.com/example/freshayes/actions/runs/1",
			},
		},
		{
			name:   "failed",
			report: StatusReport{Kind: StatusFailed, Metadata: meta, ExitCode: 23, Reason: "provider error"},
			contains: []string{
				"❌ **AI PR Review Failed** (exit code `23`)",
				"- **Reason:** provider error",
				"- **Provider / Harness / Model / Effort:** `deepseek` / `opencode` / `deepseek-v4.1-flash` / `high`",
			},
		},
		{
			name:     "timed out",
			report:   StatusReport{Kind: StatusTimedOut, Metadata: meta},
			contains: []string{"❌ **AI PR Review Failed or Timed Out**", "- **Workflow Run:** https://github.com/example/freshayes/actions/runs/1"},
		},
		{
			name:     "interrupted",
			report:   StatusReport{Kind: StatusInterrupted, Metadata: meta, ExitCode: 130},
			contains: []string{"❌ **AI PR Review Interrupted** (exit code `130`)", "- **Provider / Harness / Model / Effort:**"},
		},
		{
			name:     "cancelled",
			report:   StatusReport{Kind: StatusCancelled, Metadata: meta},
			contains: []string{"🚫 **AI PR Review Cancelled**", "- **Provider / Harness / Model / Effort:**"},
		},
		{
			name:   "handed off",
			report: StatusReport{Kind: StatusHandedOff},
			contains: []string{
				"↪️ **AI PR Review handed off**",
				"- The review was completed by the next provider; see its status comment.",
			},
		},
		{
			name:     "skipped",
			report:   StatusReport{Kind: StatusSkipped, Reason: "only lockfile changed"},
			contains: []string{"⚪ **AI PR Review skipped**", "- only lockfile changed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RenderStatus(tc.report)
			if err != nil {
				t.Fatalf("RenderStatus() error: %v", err)
			}
			for _, want := range tc.contains {
				if !strings.Contains(got, want) {
					t.Errorf("rendered status missing %q:\n%s", want, got)
				}
			}
			for _, unwanted := range tc.excludes {
				if strings.Contains(got, unwanted) {
					t.Errorf("rendered status unexpectedly contains %q:\n%s", unwanted, got)
				}
			}
		})
	}
	if _, err := RenderStatus(StatusReport{Kind: "unknown"}); err == nil {
		t.Fatal("unknown status kind must fail")
	} else if !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, review.ErrInvalidRequest) {
		t.Fatalf("unknown kind error class = %v", err)
	}
}

func TestStatusTruncationAndStampAfterTruncation(t *testing.T) {
	oversized := strings.Repeat("a", MaxStatusBytes+50)
	cut, truncated := TruncateStatusBody(oversized)
	if !truncated {
		t.Fatal("oversized body must be marked truncated")
	}
	if wantLen := MaxStatusBytes + len(TruncatedStatusNotice); len(cut) != wantLen {
		t.Fatalf("truncated length = %d, want %d", len(cut), wantLen)
	}
	if !strings.HasSuffix(cut, TruncatedStatusNotice) {
		t.Fatalf("truncated body missing notice: %q", cut[len(cut)-80:])
	}
	small := "small body"
	if got, cut := TruncateStatusBody(small); cut || got != small {
		t.Fatalf("small body changed: %q cut=%v", got, cut)
	}
	reviewBody, reviewCut := TruncateReviewBody(strings.Repeat("b", MaxReviewBytes+10))
	if !reviewCut || !strings.HasSuffix(reviewBody, TruncatedReviewNotice) || len(reviewBody) != MaxReviewBytes+len(TruncatedReviewNotice) {
		t.Fatalf("review truncation = len %d cut %v", len(reviewBody), reviewCut)
	}

	var posts, patches int32
	var mu sync.Mutex
	var captured string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/example/freshayes/issues/42/comments":
			atomic.AddInt32(&posts, 1)
			mu.Lock()
			captured = bodyFieldForHandler(raw)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":777}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/example/freshayes/issues/comments/777":
			atomic.AddInt32(&patches, 1)
			mu.Lock()
			captured = bodyFieldForHandler(raw)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newPublishTestClient(t, server, 0)
	writer, err := NewStatusWriter(StatusWriterOptions{
		Client:     client,
		Repository: "example/freshayes",
		PRNumber:   42,
		Metadata:   RunMetadata{Provider: "p", Harness: "h", Model: "m", Effort: "e"},
	})
	if err != nil {
		t.Fatal(err)
	}
	report := StatusReport{
		Kind:           StatusCompleted,
		Verdict:        "REQUEST_CHANGES",
		SubmittedEvent: "COMMENT",
		Notes:          []string{strings.Repeat("z", MaxStatusBytes+500)},
	}
	sha256Head := strings.Repeat("a", 64)
	if err := writer.Finalize(context.Background(), report, sha256Head); err != nil {
		t.Fatalf("Finalize() error: %v", err)
	}
	mu.Lock()
	body := captured
	mu.Unlock()
	if atomic.LoadInt32(&posts) != 1 || atomic.LoadInt32(&patches) != 0 {
		t.Fatalf("posts=%d patches=%d, want one create", posts, patches)
	}
	verdictAt := strings.Index(body, "- **Review verdict:** REQUEST_CHANGES")
	noticeAt := strings.Index(body, TruncatedStatusNotice)
	stamp := intake.FormatReviewStamp(sha256Head)
	stampAt := strings.Index(body, stamp)
	if verdictAt < 0 || noticeAt < 0 || stampAt < 0 {
		t.Fatalf("body missing verdict/notice/stamp:\n%s", body)
	}
	if !(verdictAt < noticeAt && noticeAt < stampAt) {
		t.Fatalf("ordering verdict=%d notice=%d stamp=%d", verdictAt, noticeAt, stampAt)
	}
	if !strings.HasSuffix(body, stamp+"\n") {
		t.Fatalf("stamp must be the final line: %q", body[len(body)-len(stamp)-4:])
	}
	if strings.Count(body, "ai-review-sha") != 1 {
		t.Fatalf("stamp must appear once:\n%s", body)
	}

	// Invalid stamps fail before any HTTP request.
	before := atomic.LoadInt32(&patches)
	if err := writer.Finalize(context.Background(), StatusReport{Kind: StatusCompleted, Verdict: "COMMENT"}, "not-a-sha"); err == nil {
		t.Fatal("invalid stamp SHA must fail")
	} else if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid stamp error = %v", err)
	}
	if atomic.LoadInt32(&patches) != before {
		t.Fatal("invalid stamp must not hit the API")
	}
}

func TestStatusWriterMaintainsOneCommentAcrossLifecycle(t *testing.T) {
	var mu sync.Mutex
	var creates, patches int32
	var patchPaths []string
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := bodyFieldForHandler(raw)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/example/freshayes/issues/42/comments":
			atomic.AddInt32(&creates, 1)
			_, _ = w.Write([]byte(`{"id":987654}`))
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/example/freshayes/issues/comments/"):
			atomic.AddInt32(&patches, 1)
			mu.Lock()
			patchPaths = append(patchPaths, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()
	client := newPublishTestClient(t, server, 0)
	writer, err := NewStatusWriter(StatusWriterOptions{
		Client:     client,
		Repository: "example/freshayes",
		PRNumber:   42,
		Metadata:   RunMetadata{Provider: "deepseek", Harness: "opencode", Model: "flash", Effort: "high"},
		MaxBytes:   MaxStatusBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := writer.Update(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Update(ctx, "second"); err != nil {
		t.Fatal(err)
	}
	handle := writer.Handle()
	if handle.CommentID != 987654 || handle.Provider != "deepseek" || handle.Model != "flash" {
		t.Fatalf("handle = %+v", handle)
	}
	// Failover refreshes the active metadata on the same comment.
	writer.SetMetadata(RunMetadata{Provider: "openrouter", Harness: "opencode", Model: "backup", Effort: "low"})
	if err := writer.Finalize(ctx, StatusReport{Kind: StatusCompleted, Verdict: "COMMENT", SubmittedEvent: "COMMENT"}, testHeadSHA); err != nil {
		t.Fatal(err)
	}
	handle = writer.Handle()
	if handle.CommentID != 987654 || handle.Provider != "openrouter" || handle.Model != "backup" || handle.Effort != "low" {
		t.Fatalf("refreshed handle = %+v", handle)
	}
	if atomic.LoadInt32(&creates) != 1 || atomic.LoadInt32(&patches) != 2 {
		t.Fatalf("creates=%d patches=%d, want 1 create and 2 patches", creates, patches)
	}
	for _, path := range patchPaths {
		if path != "/repos/example/freshayes/issues/comments/987654" {
			t.Fatalf("patched unexpected comment path %q", path)
		}
	}
	mu.Lock()
	if !strings.Contains(bodies[2], "`openrouter` / `opencode` / `backup` (`low`)") {
		t.Fatalf("updated status missing failover metadata:\n%s", bodies[2])
	}
	mu.Unlock()

	// Resuming from the persisted handle patches instead of creating a second comment.
	resumed, err := NewStatusWriter(StatusWriterOptions{
		Client:     client,
		Repository: "example/freshayes",
		PRNumber:   42,
		Handle:     handle,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.Update(ctx, "resumed"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&creates) != 1 || atomic.LoadInt32(&patches) != 3 {
		t.Fatalf("after resume creates=%d patches=%d", creates, patches)
	}
	if got := resumed.Handle().Provider; got != "openrouter" {
		t.Fatalf("resumed provider = %q", got)
	}
}

func TestStatusWriterDoesNotReplayAmbiguousCreate(t *testing.T) {
	var creates int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			atomic.AddInt32(&creates, 1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"unavailable"}`))
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	defer server.Close()
	client := newPublishTestClient(t, server, 3)
	writer, err := NewStatusWriter(StatusWriterOptions{
		Client:     client,
		Repository: "example/freshayes",
		PRNumber:   42,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := writer.Update(ctx, "start"); err == nil {
		t.Fatal("failed status create must error")
	} else if !errors.Is(err, review.ErrPublish) {
		t.Fatalf("error class = %v", err)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Fatalf("create attempts = %d, want 1 (ambiguous POST not replayed)", got)
	}
	if err := writer.Update(ctx, "cancel"); err == nil {
		t.Fatal("second update must not replay create")
	} else if !errors.Is(err, ErrStatusCreateBlocked) {
		t.Fatalf("second update error = %v, want ErrStatusCreateBlocked", err)
	}
	if got := atomic.LoadInt32(&creates); got != 1 {
		t.Fatalf("create attempts after retry = %d, want 1", got)
	}
	if writer.Handle().CommentID != 0 {
		t.Fatalf("comment id = %d, want unknown", writer.Handle().CommentID)
	}

	// A malformed success response is also treated as unresolved and not replayed.
	var malformedCreates int32
	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&malformedCreates, 1)
		_, _ = w.Write([]byte(`{"id":0}`))
	}))
	defer malformed.Close()
	w2, err := NewStatusWriter(StatusWriterOptions{
		Client:     newPublishTestClient(t, malformed, 0),
		Repository: "example/freshayes",
		PRNumber:   42,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w2.Update(ctx, "start"); err == nil || !errors.Is(err, ErrAmbiguousSubmission) {
		t.Fatalf("malformed create error = %v", err)
	}
	if err := w2.Update(ctx, "finalize"); err == nil || !errors.Is(err, ErrStatusCreateBlocked) {
		t.Fatalf("malformed create retry error = %v", err)
	}
	if got := atomic.LoadInt32(&malformedCreates); got != 1 {
		t.Fatalf("malformed create attempts = %d, want 1", got)
	}
}

func TestStatusWriterPatchRetriesSameComment(t *testing.T) {
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Error("resumed writer must not create another comment")
			http.Error(w, "unexpected create", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/repos/example/freshayes/issues/comments/55" {
			t.Errorf("path = %s", r.URL.Path)
		}
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	writer, err := NewStatusWriter(StatusWriterOptions{
		Client:     newPublishTestClient(t, server, 3),
		Repository: "example/freshayes",
		PRNumber:   42,
		Handle:     StatusHandle{CommentID: 55, Provider: "p", Harness: "h", Model: "m", Effort: "e"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Update(context.Background(), "retry"); err != nil {
		t.Fatalf("Update() error: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("patch attempts = %d, want 3", got)
	}
	if writer.Handle().CommentID != 55 || writer.Handle().Provider != "p" {
		t.Fatalf("handle mutated on retry: %+v", writer.Handle())
	}
}

func TestStatusWriterValidationAndHandlePersistence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))
	defer server.Close()
	client := newPublishTestClient(t, server, 0)

	if _, err := NewStatusWriter(StatusWriterOptions{Repository: "example/freshayes", PRNumber: 1}); err == nil {
		t.Fatal("nil client must fail")
	}
	if _, err := NewStatusWriter(StatusWriterOptions{Client: client, Repository: "bad", PRNumber: 1}); err == nil {
		t.Fatal("invalid repository must fail")
	}
	if _, err := NewStatusWriter(StatusWriterOptions{Client: client, Repository: "example/freshayes"}); err == nil {
		t.Fatal("zero PR number must fail")
	}
	if _, err := NewStatusWriter(StatusWriterOptions{Client: client, Repository: "example/freshayes", PRNumber: 1, Handle: StatusHandle{CommentID: -1}}); err == nil {
		t.Fatal("negative comment id must fail")
	}
	if _, err := NewStatusWriter(StatusWriterOptions{Client: client, Repository: "example/freshayes", PRNumber: 1, MaxBytes: -1}); err == nil {
		t.Fatal("negative max bytes must fail")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "state", "status.json")
	handle := StatusHandle{CommentID: 1234, Provider: "deepseek", Harness: "opencode", Model: "flash", Effort: "high"}
	if err := SaveStatusHandle(path, handle); err != nil {
		t.Fatalf("SaveStatusHandle() error: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	loaded, err := LoadStatusHandle(path)
	if err != nil {
		t.Fatalf("LoadStatusHandle() error: %v", err)
	}
	if loaded != handle {
		t.Fatalf("loaded = %+v, want %+v", loaded, handle)
	}
	if err := SaveStatusHandle("", handle); err == nil {
		t.Fatal("empty path must fail")
	}
	if err := SaveStatusHandle(path, StatusHandle{}); err == nil {
		t.Fatal("zero comment id must fail")
	}
	if _, err := LoadStatusHandle(""); err == nil {
		t.Fatal("empty load path must fail")
	}
	if err := os.WriteFile(path, []byte(`{"comment_id":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStatusHandle(path); err == nil {
		t.Fatal("zero comment id in file must fail")
	}
}
