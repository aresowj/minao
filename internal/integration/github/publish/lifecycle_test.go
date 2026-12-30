package publish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

type decodedReviewPayload struct {
	Body     string      `json:"body"`
	Event    ReviewEvent `json:"event"`
	CommitID string      `json:"commit_id"`
}

func decodeReviewPayload(t *testing.T, raw []byte) decodedReviewPayload {
	t.Helper()
	var payload decodedReviewPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode review payload %q: %v", raw, err)
	}
	return payload
}

func findingResult(verdict review.Verdict, markdown string, findings ...review.Finding) review.ReviewResult {
	return review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  verdict,
		Summary:  markdown,
		Markdown: markdown,
		Findings: findings,
		Attempts: []review.Attempt{{Backend: "test", Status: review.StatusCompleted, Verdict: verdict}},
	}
}

func TestPublisherRetiresOnlyMinaoOwnedBlockersOnVerifiedApproval(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		oldSHA := strings.Repeat("1", 40)
		g.reviews = []fakeReview{
			{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nminao blocker", CommitID: oldSHA},
			{ID: 222, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: "other workflow blocker", CommitID: oldSHA},
			{ID: 333, Login: "human-reviewer", State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nforged human", CommitID: oldSHA},
			{ID: 444, Login: intake.ReviewBotLogin, State: "APPROVED", Body: ReviewOwnershipMarker + "\nold approval", CommitID: oldSHA},
		}
	})
	p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictPass, "Clean"))
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if outcome.RequestedEvent != EventApprove || outcome.SubmittedEvent != EventApprove ||
		outcome.Dismissed != 1 || outcome.DismissalFailed {
		t.Fatalf("outcome = %+v", outcome)
	}
	puts := filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")
	if len(puts) != 1 || puts[0].Path != "/repos/example/minao/pulls/42/reviews/111/dismissals" {
		t.Fatalf("dismissal PUTs = %+v", puts)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d", len(posts))
	}
	payload := decodeReviewPayload(t, posts[0].Body)
	if payload.Event != EventApprove || payload.CommitID != testHeadSHA ||
		!strings.HasSuffix(payload.Body, "Review verdict: APPROVE") {
		t.Fatalf("approval payload = %+v", payload)
	}
}

func TestPublisherDowngradeDisplaysNormalizedVerdictAndLimitations(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking"}}
	})
	p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
	result := review.ReviewResult{
		Status:      review.StatusCompleted,
		Verdict:     review.VerdictPass,
		Markdown:    "Looks good\n\nReview verdict: APPROVE",
		Limitations: []string{"only half the diff was inspected"},
		Attempts:    []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
	}
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if outcome.RequestedEvent != EventComment || outcome.SubmittedEvent != EventComment || outcome.Dismissed != 0 {
		t.Fatalf("downgraded outcome = %+v", outcome)
	}
	if len(filterRequests(g.requestSnapshot(), http.MethodGet, "/reviews")) != 0 ||
		len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
		t.Fatal("downgraded COMMENT must not retire blockers")
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d", len(posts))
	}
	payload := decodeReviewPayload(t, posts[0].Body)
	if !strings.HasSuffix(payload.Body, "Review verdict: COMMENT") ||
		strings.Contains(payload.Body, "Review verdict: APPROVE") ||
		!strings.Contains(payload.Body, "only half the diff was inspected") ||
		!strings.Contains(payload.Body, downgradeLimitation) {
		t.Fatalf("downgraded body = %q", payload.Body)
	}
	status := decodeBodyField(t, filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")[0].Body)
	if !strings.Contains(status, "- **Review verdict:** COMMENT") ||
		!strings.Contains(status, "only half the diff was inspected") ||
		!strings.Contains(status, downgradeLimitation) ||
		strings.Contains(status, "APPROVE") {
		t.Fatalf("downgraded status = %q", status)
	}
}

func TestPublisherOmittedEvidenceAndNonCompletedNeverApproveOrRetire(t *testing.T) {
	t.Run("pass without attempts is downgraded and does not retire", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking"}}
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		result := review.ReviewResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Review verdict: APPROVE"}
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("PublishWithOutcome() error: %v", err)
		}
		if outcome.RequestedEvent != EventComment || outcome.SubmittedEvent != EventComment || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		payload := decodeReviewPayload(t, posts[0].Body)
		if payload.Event != EventComment || strings.Contains(payload.Body, "Review verdict: APPROVE") ||
			!strings.Contains(payload.Body, downgradeLimitation) {
			t.Fatalf("payload = %+v", payload)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodGet, "/reviews")) != 0 ||
			len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("omitted evidence must not retire blockers")
		}
	})

	t.Run("failed result never lists or dismisses blockers", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking"}}
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		result := review.ReviewResult{Status: review.StatusFailed, Summary: "provider unavailable", Limitations: []string{"partial evidence"}}
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil || outcome.ReviewSubmitted {
			t.Fatalf("failed outcome = %+v, %v", outcome, err)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodGet, "/reviews")) != 0 ||
			len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("incomplete evidence must not retire blockers")
		}
	})
}

func TestPublisherStaleHeadWithFindingsMakesNoPostOrFileRead(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.headSHA = strings.Repeat("4", 40) })
	p := newTestPublisher(t, g, PublisherOptions{})
	finding := review.Finding{Severity: review.SeverityHigh, Location: review.Location{Path: "a.go", StartLine: 1}, Description: "stale finding"}
	result := findingResult(review.VerdictChangesRequested, "Review verdict: REQUEST_CHANGES", finding)
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
	if err == nil || !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("error = %v, outcome=%+v", err, outcome)
	}
	if outcome.ReviewSubmitted {
		t.Fatalf("stale head submitted review: %+v", outcome)
	}
	requests := g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/reviews")) != 0 {
		t.Fatal("stale head must not post a review")
	}
	if len(filterRequests(requests, http.MethodPut, "/dismissals")) != 0 {
		t.Fatal("stale head must not dismiss reviews")
	}
	status := filterRequests(requests, http.MethodPost, "/issues/42/comments")
	if len(status) != 1 || !strings.Contains(decodeBodyField(t, status[0].Body), "PR head moved from the reviewed commit") {
		t.Fatalf("stale head status = %+v", status)
	}
}

func TestPublisherMissingEarlierContextNeverDismisses(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.reviewsListStatus = http.StatusInternalServerError
		g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking", CommitID: strings.Repeat("1", 40)}}
	})
	p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictPass, "Clean"))
	if err == nil || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("error = %v, outcome=%+v", err, outcome)
	}
	if !outcome.ReviewSubmitted || !outcome.DismissalFailed || outcome.Dismissed != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
		t.Fatal("missing earlier review context must not dismiss blockers")
	}
	status := decodeBodyField(t, filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")[0].Body)
	if !strings.Contains(status, "- **Review verdict:** APPROVE") ||
		!strings.Contains(status, "Could not clear stale changes-requested reviews") {
		t.Fatalf("status = %q", status)
	}
}

func TestRenderStatusCompletedIncludesLimitations(t *testing.T) {
	body, err := RenderStatus(StatusReport{Kind: StatusCompleted, Verdict: "COMMENT", SubmittedEvent: "COMMENT", Limitations: []string{"partial evidence"}})
	if err != nil {
		t.Fatalf("RenderStatus() error: %v", err)
	}
	if !strings.Contains(body, "- **Limitations:**") || !strings.Contains(body, "  - partial evidence") {
		t.Fatalf("status missing limitations section: %s", body)
	}
}
