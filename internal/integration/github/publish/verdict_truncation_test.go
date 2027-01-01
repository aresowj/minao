package publish

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aresowj/minao/internal/review"
)

const testSecretToken = "sk-abcdefgh1234567890"

var tinyVerdictBudgets = []int{1, 16, 32, 64, 128, 512}

func assertReviewBodyContract(t *testing.T, body string, maxBytes int, wantEvent ReviewEvent, forbidden ...string) {
	t.Helper()
	if !IsMinaoOwnedReviewBody(body) || strings.Count(body, ReviewOwnershipMarker) != 1 {
		t.Fatalf("review body lost single ownership marker:\n%s", body)
	}
	if len(body) > maxBytes+len(TruncatedReviewNotice) {
		t.Fatalf("review body length = %d, max = %d", len(body), maxBytes+len(TruncatedReviewNotice))
	}
	if !utf8.ValidString(body) {
		t.Fatalf("review body is not valid UTF-8: %q", body)
	}
	if got := strings.ToLower(body); strings.Count(got, "review verdict:") != 1 {
		t.Fatalf("review body must contain one verdict line:\n%s", body)
	}
	if want := reviewVerdictLine(wantEvent); !strings.HasSuffix(body, want) {
		t.Fatalf("review body suffix = %q, want %q:\n%s", body[len(body)-min(len(body), len(want)):], want, body)
	}
	for _, bad := range forbidden {
		if strings.Contains(body, bad) {
			t.Fatalf("review body retained forbidden verdict %q:\n%s", bad, body)
		}
	}
	for _, secret := range []string{testSecretToken, customSecret} {
		if strings.Contains(body, secret) {
			t.Fatalf("review body leaked secret %q:\n%s", secret, body)
		}
	}
}

func TestSubmitReviewNonCanonicalOversizedFallbackPreservesVerdict(t *testing.T) {
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		for _, maxBytes := range tinyVerdictBudgets {
			t.Run(string(event)+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
				g := newFakeGitHub(t)
				g.update(func(g *fakeGitHub) {
					g.reviewEventStatus[event] = http.StatusUnprocessableEntity
				})
				stale := EventRequestChanges
				if event == EventRequestChanges {
					stale = EventApprove
				}
				body := "Opening " + customSecret + " " + testSecretToken +
					"\nReview verdict: " + string(event) +
					"\n" + strings.Repeat("payload ", 600) +
					"\nReview verdict: " + string(stale) +
					"\ntrailing content"
				out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
					Repository: testRepo,
					PRNumber:   42,
					HeadSHA:    testHeadSHA,
					Body:       body,
					Event:      event,
					MaxBytes:   maxBytes,
					Redactor:   testRedactor(),
				})
				if err != nil {
					t.Fatalf("SubmitReview() error: %v", err)
				}
				if !out.Fallback || !out.Truncated ||
					out.RequestedEvent != event || out.SubmittedEvent != EventComment {
					t.Fatalf("outcome = %+v", out)
				}
				posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
				if len(posts) != 2 {
					t.Fatalf("review POSTs = %d, want 2", len(posts))
				}
				first := decodeReviewPayload(t, posts[0].Body)
				second := decodeReviewPayload(t, posts[1].Body)
				if first.Event != event || second.Event != EventComment ||
					first.CommitID != testHeadSHA || second.CommitID != testHeadSHA {
					t.Fatalf("payloads = %+v / %+v", first, second)
				}
				assertReviewBodyContract(t, first.Body, maxBytes, event,
					reviewVerdictLine(staleVerdictEvent(event)))
				assertReviewBodyContract(t, second.Body, maxBytes, EventComment,
					reviewVerdictLine(EventApprove), reviewVerdictLine(EventRequestChanges))
				if maxBytes >= 512 {
					for _, want := range []string{
						TruncatedReviewNotice,
						fallbackEventLimitation(event, EventComment),
						"[custom-redacted]",
						"[REDACTED]",
					} {
						if !strings.Contains(second.Body, want) {
							t.Fatalf("fallback body missing %q:\n%s", want, second.Body)
						}
					}
				}
			})
		}
	}
}

func TestSubmitReviewNonCanonicalOversizedTruncatesWithEffectiveVerdict(t *testing.T) {
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		for _, maxBytes := range []int{1, 32, 512} {
			t.Run(string(event)+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
				g := newFakeGitHub(t)
				stale := EventRequestChanges
				if event == EventRequestChanges {
					stale = EventApprove
				}
				body := "Opening " + customSecret + " " + testSecretToken +
					"\nReview verdict: " + string(stale) +
					"\n" + strings.Repeat("payload ", 600) +
					"\nReview verdict: " + string(event) +
					"\ntrailing content"
				out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
					Repository: testRepo,
					PRNumber:   42,
					HeadSHA:    testHeadSHA,
					Body:       body,
					Event:      event,
					MaxBytes:   maxBytes,
					Redactor:   testRedactor(),
				})
				if err != nil {
					t.Fatalf("SubmitReview() error: %v", err)
				}
				if out.Fallback || !out.Truncated ||
					out.RequestedEvent != event || out.SubmittedEvent != event {
					t.Fatalf("outcome = %+v", out)
				}
				posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
				if len(posts) != 1 {
					t.Fatalf("review POSTs = %d, want 1", len(posts))
				}
				payload := decodeReviewPayload(t, posts[0].Body)
				if payload.Event != event || payload.CommitID != testHeadSHA {
					t.Fatalf("payload = %+v", payload)
				}
				assertReviewBodyContract(t, payload.Body, maxBytes, event,
					reviewVerdictLine(staleVerdictEvent(event)))
				if maxBytes >= 512 {
					if !strings.Contains(payload.Body, TruncatedReviewNotice) ||
						!strings.Contains(payload.Body, "[custom-redacted]") ||
						!strings.Contains(payload.Body, "[REDACTED]") {
						t.Fatalf("truncated body missing notice/redaction:\n%s", payload.Body)
					}
				}
			})
		}
	}
}

func staleVerdictEvent(event ReviewEvent) ReviewEvent {
	if event == EventRequestChanges {
		return EventApprove
	}
	return EventRequestChanges
}

func canonicalVerdictResult(verdict review.Verdict) review.ReviewResult {
	summary := "Summary " + customSecret + " " + testSecretToken + "\n" + strings.Repeat("presentation ", 600)
	if verdict == review.VerdictPass {
		return completedResult(verdict, summary)
	}
	result := findingResult(verdict, summary, review.Finding{
		Severity:       review.SeverityHigh,
		Location:       review.Location{Path: "a.go", StartLine: 1},
		Description:    "important finding",
		Recommendation: "fix it",
	})
	result.Limitations = []string{"partial evidence"}
	return result
}

func TestPublisherCanonicalOversizedFallbackPreservesVerdict(t *testing.T) {
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		verdict := review.VerdictPass
		if event == EventRequestChanges {
			verdict = review.VerdictChangesRequested
		}
		for _, maxBytes := range tinyVerdictBudgets {
			t.Run(string(event)+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
				g := newFakeGitHub(t)
				g.update(func(g *fakeGitHub) {
					g.reviewEventStatus[event] = http.StatusUnprocessableEntity
				})
				p := newTestPublisher(t, g, PublisherOptions{
					ApprovalPolicy: ApprovalPolicyApprove,
					MaxReviewBytes: maxBytes,
					Redactor:       testRedactor(),
				})
				out, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), canonicalVerdictResult(verdict))
				if err != nil {
					t.Fatalf("PublishWithOutcome() error: %v", err)
				}
				if !out.ReviewSubmitted || !out.Fallback || !out.Truncated ||
					out.RequestedEvent != event || out.SubmittedEvent != EventComment {
					t.Fatalf("outcome = %+v", out)
				}
				posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
				if len(posts) != 2 {
					t.Fatalf("review POSTs = %d, want 2", len(posts))
				}
				first := decodeReviewPayload(t, posts[0].Body)
				second := decodeReviewPayload(t, posts[1].Body)
				if first.Event != event || second.Event != EventComment ||
					first.CommitID != testHeadSHA || second.CommitID != testHeadSHA {
					t.Fatalf("payloads = %+v / %+v", first, second)
				}
				assertReviewBodyContract(t, first.Body, maxBytes, event,
					reviewVerdictLine(staleVerdictEvent(event)))
				assertReviewBodyContract(t, second.Body, maxBytes, EventComment,
					reviewVerdictLine(EventApprove), reviewVerdictLine(EventRequestChanges))
				if maxBytes >= 512 {
					for _, want := range []string{
						TruncatedReviewNotice,
						fallbackEventLimitation(event, EventComment),
						"[custom-redacted]",
						"[REDACTED]",
					} {
						if !strings.Contains(second.Body, want) {
							t.Fatalf("fallback body missing %q:\n%s", want, second.Body)
						}
					}
				}
			})
		}
	}
}

func TestSubmitReviewCanonicalOversizedTruncatesWithEffectiveVerdict(t *testing.T) {
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		verdict := review.VerdictPass
		if event == EventRequestChanges {
			verdict = review.VerdictChangesRequested
		}
		for _, maxBytes := range []int{1, 32, 512} {
			t.Run(string(event)+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
				g := newFakeGitHub(t)
				body := renderReviewBody(canonicalVerdictResult(verdict), event, []string{"partial evidence"})
				out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
					Repository: testRepo,
					PRNumber:   42,
					HeadSHA:    testHeadSHA,
					Body:       body,
					Event:      event,
					MaxBytes:   maxBytes,
					Redactor:   testRedactor(),
				})
				if err != nil {
					t.Fatalf("SubmitReview() error: %v", err)
				}
				if out.Fallback || !out.Truncated ||
					out.RequestedEvent != event || out.SubmittedEvent != event {
					t.Fatalf("outcome = %+v", out)
				}
				posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
				if len(posts) != 1 {
					t.Fatalf("review POSTs = %d, want 1", len(posts))
				}
				payload := decodeReviewPayload(t, posts[0].Body)
				if payload.Event != event || payload.CommitID != testHeadSHA {
					t.Fatalf("payload = %+v", payload)
				}
				assertReviewBodyContract(t, payload.Body, maxBytes, event,
					reviewVerdictLine(staleVerdictEvent(event)))
				if maxBytes >= 512 {
					if !strings.Contains(payload.Body, TruncatedReviewNotice) ||
						!strings.Contains(payload.Body, "[custom-redacted]") ||
						!strings.Contains(payload.Body, "[REDACTED]") {
						t.Fatalf("truncated body missing notice/redaction:\n%s", payload.Body)
					}
				}
			})
		}
	}
}

func TestSubmitReviewSentinelStrippingRedactorPreservesFallbackVerdict(t *testing.T) {
	redactor := RedactFunc(func(value string) string {
		value = strings.ReplaceAll(value, canonicalReviewSentinel, "")
		value = strings.ReplaceAll(value, customSecret, "[custom-redacted]")
		return value
	})
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		verdict := review.VerdictPass
		if event == EventRequestChanges {
			verdict = review.VerdictChangesRequested
		}
		for _, maxBytes := range []int{16, 128, 512} {
			t.Run(string(event)+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
				g := newFakeGitHub(t)
				g.update(func(g *fakeGitHub) {
					g.reviewEventStatus[event] = http.StatusUnprocessableEntity
				})
				body := renderReviewBody(canonicalVerdictResult(verdict), event, []string{"partial evidence"})
				out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
					Repository: testRepo,
					PRNumber:   42,
					HeadSHA:    testHeadSHA,
					Body:       body,
					Event:      event,
					MaxBytes:   maxBytes,
					Redactor:   redactor,
				})
				if err != nil {
					t.Fatalf("SubmitReview() error: %v", err)
				}
				if !out.Fallback || !out.Truncated ||
					out.RequestedEvent != event || out.SubmittedEvent != EventComment {
					t.Fatalf("outcome = %+v", out)
				}
				posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
				if len(posts) != 2 {
					t.Fatalf("review POSTs = %d, want 2", len(posts))
				}
				first := decodeReviewPayload(t, posts[0].Body)
				second := decodeReviewPayload(t, posts[1].Body)
				if first.Event != event || second.Event != EventComment ||
					first.CommitID != testHeadSHA || second.CommitID != testHeadSHA {
					t.Fatalf("payloads = %+v / %+v", first, second)
				}
				assertReviewBodyContract(t, first.Body, maxBytes, event,
					reviewVerdictLine(staleVerdictEvent(event)))
				assertReviewBodyContract(t, second.Body, maxBytes, EventComment,
					reviewVerdictLine(EventApprove), reviewVerdictLine(EventRequestChanges))
				if maxBytes >= 512 {
					for _, want := range []string{
						TruncatedReviewNotice,
						fallbackEventLimitation(event, EventComment),
						"[custom-redacted]",
						"[REDACTED]",
					} {
						if !strings.Contains(second.Body, want) {
							t.Fatalf("fallback body missing %q:\n%s", want, second.Body)
						}
					}
				}
			})
		}
	}
}

func TestSubmitReviewEmptyBodyFallbackPreservesSingleMarker(t *testing.T) {
	for _, event := range []ReviewEvent{EventApprove, EventRequestChanges} {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "empty", body: ""},
			{name: "newlines", body: "\n\r\n"},
			{name: "marker_only", body: ReviewOwnershipMarker},
		} {
			for _, maxBytes := range []int{16, 512, MaxReviewBytes} {
				t.Run(string(event)+"/"+tc.name+"/budget="+strconv.Itoa(maxBytes), func(t *testing.T) {
					g := newFakeGitHub(t)
					g.update(func(g *fakeGitHub) {
						g.reviewEventStatus[event] = http.StatusUnprocessableEntity
					})
					out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
						Repository: testRepo,
						PRNumber:   42,
						HeadSHA:    testHeadSHA,
						Body:       tc.body,
						Event:      event,
						MaxBytes:   maxBytes,
					})
					if err != nil {
						t.Fatalf("SubmitReview() error: %v", err)
					}
					if !out.Fallback || out.RequestedEvent != event || out.SubmittedEvent != EventComment {
						t.Fatalf("outcome = %+v", out)
					}
					posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
					if len(posts) != 2 {
						t.Fatalf("review POSTs = %d, want 2", len(posts))
					}
					second := decodeReviewPayload(t, posts[1].Body)
					if second.Event != EventComment || second.CommitID != testHeadSHA {
						t.Fatalf("fallback payload = %+v", second)
					}
					assertReviewBodyContract(t, second.Body, maxBytes, EventComment,
						reviewVerdictLine(EventApprove), reviewVerdictLine(EventRequestChanges))
					if maxBytes >= 512 && !strings.Contains(second.Body, fallbackEventLimitation(event, EventComment)) {
						t.Fatalf("fallback body missing limitation:\n%s", second.Body)
					}
				})
			}
		}
	}
}
