package publish

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/reconcile"
	"github.com/aresowj/minao/internal/review"
)

const customSecret = "internal-secret-project"

func testRedactor() Redactor {
	return RedactFunc(func(value string) string {
		return strings.ReplaceAll(value, customSecret, "[custom-redacted]")
	})
}

func TestSubmitReviewRedactsSecretsBeforePosting(t *testing.T) {
	g := newFakeGitHub(t)
	secret := "sk-abcdefgh1234567890"
	bearer := "Bearer tok_abcdef123456"
	basicCredential := "dXNlcjpwYXNzd29yZA=="
	tokenCredential := "tok_secretCredential987"
	password := "password=hunter2222"
	privateKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----"
	body := strings.Join([]string{
		"Review " + secret + " and " + customSecret,
		bearer,
		privateKey,
		"Proxy-Authorization: Basic " + basicCredential,
		"Authorization: Token " + tokenCredential,
		password,
	}, "\n")
	out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       body,
		Event:      EventComment,
		Redactor:   testRedactor(),
	})
	if err != nil {
		t.Fatalf("SubmitReview() error: %v", err)
	}
	if out.Truncated || out.SubmittedEvent != EventComment {
		t.Fatalf("outcome = %+v", out)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(posts))
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(posts[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{secret, "tok_abcdef123456", basicCredential, tokenCredential, "hunter2222", "MIIEowIBAAKCAQEA", customSecret} {
		if strings.Contains(payload.Body, leaked) {
			t.Errorf("review payload leaked %q:\n%s", leaked, payload.Body)
		}
	}
	if !strings.Contains(payload.Body, "[custom-redacted]") || !strings.Contains(payload.Body, "[REDACTED]") || !strings.Contains(payload.Body, "[REDACTED PRIVATE KEY]") {
		t.Errorf("review payload missing redaction markers:\n%s", payload.Body)
	}
}

func TestStatusWriterRedactsSecrets(t *testing.T) {
	secret := "sk-abcdefgh1234567890"
	privateKey := "-----BEGIN PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END PRIVATE KEY-----"
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, bodyFieldForHandler(raw))
		mu.Unlock()
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":4242}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	writer, err := NewStatusWriter(StatusWriterOptions{
		Client:     newPublishTestClient(t, server, 0),
		Repository: testRepo,
		PRNumber:   42,
		Redactor:   testRedactor(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := writer.Update(ctx, "progress "+secret+" "+customSecret); err != nil {
		t.Fatal(err)
	}
	report := StatusReport{
		Kind:   StatusFailed,
		Reason: "failed with " + secret + " and " + customSecret + "\n" + privateKey,
		Notes:  []string{"Authorization: Token tok_secretCredential987"},
	}
	if err := writer.Finalize(ctx, report, ""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("captured bodies = %d, want 2", len(bodies))
	}
	for _, body := range bodies {
		for _, leaked := range []string{secret, customSecret, "MIIEowIBAAKCAQEA", "tok_secretCredential987"} {
			if strings.Contains(body, leaked) {
				t.Errorf("status body leaked %q:\n%s", leaked, body)
			}
		}
	}
	if !strings.Contains(bodies[0], "[custom-redacted]") || !strings.Contains(bodies[0], "[REDACTED]") {
		t.Errorf("updated status missing redaction markers:\n%s", bodies[0])
	}
	if !strings.Contains(bodies[1], "[custom-redacted]") || !strings.Contains(bodies[1], "[REDACTED]") || !strings.Contains(bodies[1], "[REDACTED PRIVATE KEY]") {
		t.Errorf("finalized status missing redaction markers:\n%s", bodies[1])
	}

	rendered, err := RenderStatus(StatusReport{Kind: StatusFailed, Reason: "leaked " + secret + "\n" + privateKey})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rendered, secret) || strings.Contains(rendered, "MIIEowIBAAKCAQEA") {
		t.Fatalf("RenderStatus leaked secrets:\n%s", rendered)
	}
}

func TestFailureMessagesRedactSecrets(t *testing.T) {
	secret := "ghp_abcdefghijklmnop123456"
	builtIn := newFailure("target", "op", errors.New("request failed with "+secret+"; Authorization: Token tok_secretCredential987"))
	if strings.Contains(builtIn.Message, secret) || strings.Contains(builtIn.Message, "tok_secretCredential987") {
		t.Fatalf("Failure.Message leaked secret: %q", builtIn.Message)
	}
	if !strings.Contains(builtIn.Message, "[REDACTED]") {
		t.Fatalf("Failure.Message missing redaction marker: %q", builtIn.Message)
	}
	custom := newFailureWithRedactor(testRedactor(), "target", "op", errors.New("failed for "+customSecret+" and "+secret))
	if strings.Contains(custom.Message, customSecret) || strings.Contains(custom.Message, secret) {
		t.Fatalf("custom Failure.Message leaked secret: %q", custom.Message)
	}
	if !strings.Contains(custom.Message, "[custom-redacted]") {
		t.Fatalf("custom Failure.Message missing custom marker: %q", custom.Message)
	}
}

func TestSubmitReviewCommentAmbiguousErrors(t *testing.T) {
	for _, status := range []int{
		http.StatusRequestTimeout,
		http.StatusConflict,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			g := newFakeGitHub(t)
			g.update(func(g *fakeGitHub) { g.reviewSubmitStatus = status })
			out, err := SubmitReview(context.Background(), g.client(t, 3), SubmitRequest{
				Repository: testRepo,
				PRNumber:   42,
				HeadSHA:    testHeadSHA,
				Body:       "body",
				Event:      EventComment,
			})
			if err == nil || !errors.Is(err, ErrAmbiguousSubmission) || !errors.Is(err, review.ErrPublish) {
				t.Fatalf("error = %v, outcome=%+v", err, out)
			}
			if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
				t.Fatalf("review POSTs = %d, want 1", got)
			}
		})
	}
	// Definite rejection of COMMENT remains non-ambiguous and is not retried.
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.reviewSubmitStatus = http.StatusUnprocessableEntity })
	_, err := SubmitReview(context.Background(), g.client(t, 3), SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       "body",
		Event:      EventComment,
	})
	if err == nil || errors.Is(err, ErrAmbiguousSubmission) || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("comment rejection error = %v", err)
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
		t.Fatalf("review POSTs = %d, want 1", got)
	}
}

func TestSubmitReviewPreservesTrustedCheckpointMarker(t *testing.T) {
	scope := reconcile.Scope{Repository: testRepo, Kind: reconcile.ScopeKindPR, Name: "42"}
	state := reconcile.NewState(scope)
	marker, err := reconcile.EncodeCheckpoint(scope, state)
	if err != nil {
		t.Fatalf("EncodeCheckpoint: %v", err)
	}
	body := marker + "\n## Review\n\nReview verdict: COMMENT\n"
	g := newFakeGitHub(t)
	if _, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       body,
		Event:      EventComment,
		Redactor:   testRedactor(),
	}); err != nil {
		t.Fatalf("SubmitReview: %v", err)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(posts))
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(posts[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(strings.TrimSpace(payload.Body), "<!-- "+reconcile.CheckpointVersion+" ") {
		t.Fatalf("checkpoint marker was corrupted by redaction: %q", payload.Body)
	}
	if _, found, err := reconcile.ExtractCheckpoint(scope, payload.Body); err != nil || !found {
		t.Fatalf("published checkpoint found=%v err=%v body=%q", found, err, payload.Body)
	}
}
