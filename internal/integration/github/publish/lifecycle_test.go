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
	Body     string          `json:"body"`
	Event    ReviewEvent     `json:"event"`
	CommitID string          `json:"commit_id"`
	Comments []InlineComment `json:"comments"`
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

func TestInlineCommentPlanningAndPayloadFallback(t *testing.T) {
	findings := []review.Finding{
		{Severity: review.SeverityHigh, Location: review.Location{Path: "a.go", StartLine: 2, EndLine: 3}, Description: "changed line finding", Recommendation: "fix it"},
		{Severity: review.SeverityLow, Location: review.Location{Path: "a.go", StartLine: 4}, Description: "context line finding"},
		{Severity: review.SeverityLow, Location: review.Location{Path: "a.go"}, Description: "path only finding"},
		{Severity: review.SeverityMedium, Location: review.Location{Path: "../evil.go", StartLine: 1}, Description: "invalid path finding"},
		{Severity: review.SeverityLow, Location: review.Location{Path: "b.go", StartLine: 1}, Description: "unchanged line finding"},
	}
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.files = []fakeFile{
			{Filename: "a.go", Status: "modified", Patch: "@@ -1,4 +1,5 @@\n line1\n-old\n+new1\n+new2\n line4\n"},
			{Filename: "b.go", Status: "modified", Patch: "@@ -1,1 +1,1 @@\n onlycontext\n"},
			{Filename: "gone.go", Status: "removed", Patch: "@@ -1 +0,0 @@\n-deleted\n"},
		}
	})
	comments, err := PlanInlineComments(context.Background(), g.client(t, 0), testRepo, 42, testHeadSHA, findings)
	if err != nil {
		t.Fatalf("PlanInlineComments() error: %v", err)
	}
	if len(comments) != 1 || comments[0].Path != "a.go" || comments[0].Line != 2 || comments[0].Side != "RIGHT" ||
		!strings.Contains(comments[0].Body, "changed line finding") || !strings.Contains(comments[0].Body, "Recommendation: fix it") {
		t.Fatalf("inline comments = %+v", comments)
	}
	g.clearRequests()
	p := newTestPublisher(t, g, PublisherOptions{})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(),
		findingResult(review.VerdictChangesRequested, "Summary Review verdict: APPROVE", findings...))
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if !outcome.ReviewSubmitted || outcome.RequestedEvent != EventRequestChanges || outcome.SubmittedEvent != EventRequestChanges {
		t.Fatalf("outcome = %+v", outcome)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(posts))
	}
	payload := decodeReviewPayload(t, posts[0].Body)
	if payload.Event != EventRequestChanges || payload.CommitID != testHeadSHA || len(payload.Comments) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.Comments[0].Path != "a.go" || payload.Comments[0].Line != 2 {
		t.Fatalf("inline payload = %+v", payload.Comments)
	}
	if !strings.Contains(payload.Body, "changed line finding") || !strings.Contains(payload.Body, "context line finding") ||
		!strings.Contains(payload.Body, "unchanged line finding") ||
		!strings.HasSuffix(payload.Body, "Review verdict: REQUEST_CHANGES") ||
		strings.Contains(payload.Body, "Review verdict: APPROVE") {
		t.Fatalf("summary fallback body = %q", payload.Body)
	}

	t.Run("files failure retains summary fallback", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.filesStatus = http.StatusInternalServerError })
		p := newTestPublisher(t, g, PublisherOptions{})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(),
			findingResult(review.VerdictChangesRequested, "Summary", findings[0]))
		if err != nil || !outcome.ReviewSubmitted {
			t.Fatalf("fallback publish = %+v, %v", outcome, err)
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		if len(posts) != 1 {
			t.Fatalf("review POSTs = %d, want 1", len(posts))
		}
		payload := decodeReviewPayload(t, posts[0].Body)
		if len(payload.Comments) != 0 || !strings.Contains(payload.Body, "changed line finding") {
			t.Fatalf("fallback payload = %+v", payload)
		}
	})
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
	if len(filterRequests(requests, http.MethodGet, "/files")) != 0 {
		t.Fatal("stale head must not read changed files")
	}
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

func TestSubmitReviewValidatesInlineCommentsBeforeHTTP(t *testing.T) {
	g := newFakeGitHub(t)
	client := g.client(t, 0)
	cases := [][]InlineComment{
		{{Path: "../escape.go", Body: "x", Line: 1}},
		{{Path: "a.go", Body: " ", Line: 1}},
		{{Path: "a.go", Body: "x", Line: 0}},
		{{Path: "a.go", Body: "x", Line: 2, StartLine: 3}},
		{{Path: "a.go", Body: "x", Line: 1, Side: "BOTH"}},
	}
	for _, comments := range cases {
		_, err := SubmitReview(context.Background(), client, SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Body: "body", Event: EventComment, Comments: comments,
		})
		if err == nil || !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("SubmitReview(%+v) error = %v", comments, err)
		}
	}
	if len(g.requestSnapshot()) != 0 {
		t.Fatalf("invalid comments made requests: %+v", g.requestSnapshot())
	}

	body, err := RenderStatus(StatusReport{Kind: StatusCompleted, Verdict: "COMMENT", SubmittedEvent: "COMMENT", Limitations: []string{"partial evidence"}})
	if err != nil {
		t.Fatalf("RenderStatus() error: %v", err)
	}
	if !strings.Contains(body, "- **Limitations:**") || !strings.Contains(body, "  - partial evidence") {
		t.Fatalf("status missing limitations section: %s", body)
	}
}
