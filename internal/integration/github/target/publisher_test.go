package target

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/integration/github/publish"
	"github.com/aresowj/minao/internal/review"
)

func TestUpdateAutoFixStatusPreservesReviewStamp(t *testing.T) {
	const headSHA = "1111111111111111111111111111111111111111"
	cases := []struct {
		name   string
		status review.FixStatus
	}{
		{name: "no fixes", status: review.FixStatusNoFixes},
		{name: "disabled", status: review.FixStatusDisabled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var records []targetRecord
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				records = append(records, targetRecord{Method: r.Method, Path: r.URL.Path, Body: string(body)})
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/42/comments"):
					_, _ = w.Write([]byte(`{"id":1001}`))
				case r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/issues/comments/1001"):
					_, _ = w.Write([]byte(`{}`))
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"message":"not found"}`))
				}
			}))
			defer server.Close()
			client, err := intake.NewClient(intake.ClientOptions{BaseURL: server.URL, Token: "test-token-value"})
			if err != nil {
				t.Fatal(err)
			}
			pub, err := newPublisher(publish.PublisherOptions{
				Client:          client,
				Repository:      "example/review",
				PRNumber:        42,
				ExpectedHeadSHA: headSHA,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := pub.pub.Finalize(context.Background(), publish.StatusReport{
				Kind:           publish.StatusCompleted,
				Verdict:        "COMMENT",
				SubmittedEvent: "COMMENT",
			}, headSHA); err != nil {
				t.Fatalf("seed completed status: %v", err)
			}
			pub.outcome = publish.PublishOutcome{RequestedEvent: publish.EventComment, SubmittedEvent: publish.EventComment}
			if err := pub.UpdateAutoFixStatus(context.Background(), review.ReviewResult{
				AutoFix: &review.FixOutcome{Status: tc.status, ReasonCode: "test_reason"},
			}); err != nil {
				t.Fatalf("UpdateAutoFixStatus: %v", err)
			}
			mu.Lock()
			snapshot := append([]targetRecord(nil), records...)
			mu.Unlock()
			lastPatch := ""
			creates := 0
			for _, record := range snapshot {
				if record.Method == http.MethodPost && strings.HasSuffix(record.Path, "/issues/42/comments") {
					creates++
				}
				if record.Method == http.MethodPatch && strings.Contains(record.Path, "/issues/comments/") {
					lastPatch = record.Body
				}
			}
			if creates != 1 || lastPatch == "" {
				t.Fatalf("status comments creates=%d lastPatch=%q, want seeded comment update", creates, lastPatch)
			}
			var payload struct {
				Body string `json:"body"`
			}
			if err := json.Unmarshal([]byte(lastPatch), &payload); err != nil {
				t.Fatalf("decode status patch: %v", err)
			}
			body := payload.Body
			wantStamp := intake.FormatReviewStamp(headSHA)
			if !strings.Contains(body, wantStamp) {
				t.Fatalf("auto-fix completed status lost review stamp %q:\n%s", wantStamp, body)
			}
			if strings.Count(body, "ai-review-sha") != 1 {
				t.Fatalf("auto-fix completed status must contain exactly one review stamp:\n%s", body)
			}
			if !strings.Contains(body, "- **Auto-Fix:** "+string(tc.status)) {
				t.Fatalf("auto-fix completed status missing outcome %q:\n%s", tc.status, body)
			}
		})
	}
}
