package publish

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

func TestPlanInlineCommentsBoundsHugeModelRange(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.files = []fakeFile{{
			Filename: "a.go",
			Status:   "modified",
			Patch:    "@@ -1,2 +1,3 @@\n line1\n+added\n line3\n",
		}}
	})
	maxInt := int(^uint(0) >> 1)
	findings := []review.Finding{
		{Severity: review.SeverityHigh, Location: review.Location{Path: "a.go", StartLine: 11, EndLine: maxInt}, Description: "huge range"},
		{Severity: review.SeverityMedium, Location: review.Location{Path: "a.go", StartLine: 1, EndLine: maxInt}, Description: "range includes changed line"},
	}
	comments, err := PlanInlineComments(context.Background(), g.client(t, 0), testRepo, 42, testHeadSHA, findings)
	if err != nil {
		t.Fatalf("PlanInlineComments() error: %v", err)
	}
	if len(comments) != 1 || comments[0].Path != "a.go" || comments[0].Line != 2 {
		t.Fatalf("bounded inline comments = %+v", comments)
	}
}

func TestPublisherRetirementFailsClosedOnUncertainContext(t *testing.T) {
	oldSHA := strings.Repeat("1", 40)
	approveResult := func() review.ReviewResult {
		return completedResult(review.VerdictPass, "Clean")
	}
	baseReviews := func() []fakeReview {
		return []fakeReview{{
			ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED",
			Body: ReviewOwnershipMarker + "\nold blocker", CommitID: oldSHA,
		}}
	}

	t.Run("newer blocker after approval is never dismissed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = baseReviews()
			g.postReviewExtras = []fakeReview{{
				ID: 888, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED",
				Body: ReviewOwnershipMarker + "\nnewer blocker", CommitID: oldSHA,
			}}
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err != nil {
			t.Fatalf("PublishWithOutcome() error: %v", err)
		}
		if outcome.Dismissed != 1 {
			t.Fatalf("dismissed = %d, want only earlier blocker: %+v", outcome.Dismissed, outcome)
		}
		puts := filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")
		if len(puts) != 1 || puts[0].Path != "/repos/example/minao/pulls/42/reviews/111/dismissals" {
			t.Fatalf("dismissal PUTs = %+v", puts)
		}
	})

	t.Run("same-head blocker is not superseded", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = []fakeReview{{
				ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED",
				Body: ReviewOwnershipMarker + "\nsame head blocker", CommitID: testHeadSHA,
			}}
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err != nil {
			t.Fatalf("PublishWithOutcome() error: %v", err)
		}
		if outcome.Dismissed != 0 || outcome.DismissalFailed {
			t.Fatalf("same-head outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("same-head blocker was dismissed")
		}
	})

	t.Run("missing approving review fails closed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = baseReviews()
			g.omitPostedReview = true
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err == nil || !errors.Is(err, ErrUncertainReviewContext) {
			t.Fatalf("error = %v, outcome = %+v", err, outcome)
		}
		if !outcome.DismissalFailed || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("uncertain order dismissed a review")
		}
	})

	t.Run("head moved after approval fails closed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = baseReviews()
			g.headAfterReviewPost = strings.Repeat("4", 40)
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err == nil || !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("error = %v, outcome = %+v", err, outcome)
		}
		if !outcome.DismissalFailed || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("moved head dismissed a review")
		}
	})

	t.Run("uncertain approving identity fails closed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = baseReviews()
			g.reviewResponseAuthor = "other-app[bot]"
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err == nil || !errors.Is(err, ErrUncertainReviewContext) {
			t.Fatalf("error = %v, outcome = %+v", err, outcome)
		}
		if !outcome.DismissalFailed || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("uncertain identity dismissed a review")
		}
	})

	t.Run("missing blocker commit context fails closed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = baseReviews()
			g.reviews[0].CommitID = ""
		})
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), approveResult())
		if err == nil || !errors.Is(err, ErrUncertainReviewContext) {
			t.Fatalf("error = %v, outcome = %+v", err, outcome)
		}
		if !outcome.DismissalFailed || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("uncertain blocker commit dismissed a review")
		}
	})
}

func TestSubmitReviewBoundsInlineCommentsAfterRedaction(t *testing.T) {
	g := newFakeGitHub(t)
	redactor := RedactFunc(func(value string) string {
		if strings.Contains(value, "EXPAND") {
			return strings.Repeat("z", MaxInlineCommentBytes+2000)
		}
		return value
	})
	client := g.client(t, 0)
	out, err := SubmitReview(context.Background(), client, SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       "summary Review verdict: REQUEST_CHANGES",
		Event:      EventRequestChanges,
		Comments: []InlineComment{{
			Path: "a.go",
			Line: 2,
			Side: "RIGHT",
			Body: "**[HIGH]** EXPAND",
		}},
		Redactor: redactor,
	})
	if err != nil {
		t.Fatalf("SubmitReview() error: %v", err)
	}
	if out.ReviewID != 987654 || out.Author != intake.ReviewBotLogin {
		t.Fatalf("outcome = %+v", out)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(posts))
	}
	payload := decodeReviewPayload(t, posts[0].Body)
	if len(payload.Comments) != 1 {
		t.Fatalf("comments payload = %+v", payload.Comments)
	}
	commentBody := payload.Comments[0].Body
	if len(commentBody) != MaxInlineCommentBytes+len(TruncatedInlineCommentNotice) ||
		!strings.HasSuffix(commentBody, TruncatedInlineCommentNotice) {
		t.Fatalf("inline comment length = %d, suffix ok=%v", len(commentBody), strings.HasSuffix(commentBody, TruncatedInlineCommentNotice))
	}
	if !strings.HasPrefix(commentBody, strings.Repeat("z", MaxInlineCommentBytes)) {
		t.Fatal("redacted inline body was not truncated after redaction")
	}
}

func TestSubmitReviewSummaryOnlyFallbackOnInlineRejection(t *testing.T) {
	t.Run("request changes preserves event without comments", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.rejectWithComments = true })
		out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA,
			Body: "Summary Review verdict: REQUEST_CHANGES", Event: EventRequestChanges,
			Comments: []InlineComment{{Path: "a.go", Line: 2, Body: "finding"}},
		})
		if err != nil {
			t.Fatalf("SubmitReview() error: %v", err)
		}
		if out.RequestedEvent != EventRequestChanges || out.SubmittedEvent != EventRequestChanges ||
			out.Fallback || !out.InlineFallback || out.ReviewID != 987654 {
			t.Fatalf("outcome = %+v", out)
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		if len(posts) != 2 {
			t.Fatalf("review POSTs = %d, want 2", len(posts))
		}
		first := decodeReviewPayload(t, posts[0].Body)
		second := decodeReviewPayload(t, posts[1].Body)
		if len(first.Comments) != 1 || len(second.Comments) != 0 ||
			first.CommitID != testHeadSHA || second.CommitID != testHeadSHA ||
			first.Event != EventRequestChanges || second.Event != EventRequestChanges ||
			first.Body != second.Body {
			t.Fatalf("summary fallback payloads = %+v / %+v", first, second)
		}
	})

	t.Run("comment event retries summary-only", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.rejectWithComments = true })
		out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA,
			Body: "Summary Review verdict: COMMENT", Event: EventComment,
			Comments: []InlineComment{{Path: "a.go", Line: 2, Body: "finding"}},
		})
		if err != nil {
			t.Fatalf("SubmitReview() error: %v", err)
		}
		if out.RequestedEvent != EventComment || out.SubmittedEvent != EventComment ||
			out.Fallback || !out.InlineFallback {
			t.Fatalf("outcome = %+v", out)
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		if len(posts) != 2 {
			t.Fatalf("review POSTs = %d, want 2", len(posts))
		}
		if len(decodeReviewPayload(t, posts[1].Body).Comments) != 0 {
			t.Fatal("summary-only retry still carried comments")
		}
	})

	t.Run("event and inline rejection fall through to comment summary-only", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.rejectWithComments = true
			g.reviewEventStatus[EventRequestChanges] = http.StatusUnprocessableEntity
		})
		out, err := SubmitReview(context.Background(), g.client(t, 0), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA,
			Body: "Summary Review verdict: REQUEST_CHANGES", Event: EventRequestChanges,
			Comments: []InlineComment{{Path: "a.go", Line: 2, Body: "finding"}},
		})
		if err != nil {
			t.Fatalf("SubmitReview() error: %v", err)
		}
		if out.RequestedEvent != EventRequestChanges || out.SubmittedEvent != EventComment ||
			!out.Fallback || !out.InlineFallback {
			t.Fatalf("outcome = %+v", out)
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		if len(posts) != 3 {
			t.Fatalf("review POSTs = %d, want 3", len(posts))
		}
		for i, post := range posts {
			payload := decodeReviewPayload(t, post.Body)
			if payload.CommitID != testHeadSHA {
				t.Fatalf("post %d commit_id = %q", i, payload.CommitID)
			}
		}
		last := decodeReviewPayload(t, posts[2].Body)
		if last.Event != EventComment || len(last.Comments) != 0 {
			t.Fatalf("final fallback payload = %+v", last)
		}
	})
}

func TestPublisherInlineRejectionFallsBackToSummaryWithLimitation(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.files = []fakeFile{{
			Filename: "a.go",
			Status:   "modified",
			Patch:    "@@ -1,1 +1,2 @@\n line1\n+added\n",
		}}
		g.rejectWithComments = true
	})
	finding := review.Finding{Severity: review.SeverityHigh, Location: review.Location{Path: "a.go", StartLine: 2}, Description: "inline rejected finding"}
	p := newTestPublisher(t, g, PublisherOptions{})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(),
		findingResult(review.VerdictChangesRequested, "Summary", finding))
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if !outcome.ReviewSubmitted || !outcome.InlineFallback || outcome.SubmittedEvent != EventRequestChanges {
		t.Fatalf("outcome = %+v", outcome)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 2 {
		t.Fatalf("review POSTs = %d, want 2", len(posts))
	}
	last := decodeReviewPayload(t, posts[1].Body)
	if len(last.Comments) != 0 || !strings.Contains(last.Body, "inline rejected finding") ||
		!strings.Contains(last.Body, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("summary fallback = %+v", last)
	}
	status := decodeBodyField(t, filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")[0].Body)
	if !strings.Contains(status, "Inline comments were rejected by GitHub; findings remain in the review summary.") {
		t.Fatalf("status missing inline fallback limitation:\n%s", status)
	}
}

func TestRenderStatusSkippedIncludesLimitations(t *testing.T) {
	body, err := RenderStatus(StatusReport{
		Kind:        StatusSkipped,
		Reason:      "only lockfile changed",
		Limitations: []string{"partial evidence", "second limitation"},
	})
	if err != nil {
		t.Fatalf("RenderStatus() error: %v", err)
	}
	if !strings.Contains(body, "- **Limitations:**") ||
		!strings.Contains(body, "  - partial evidence") ||
		!strings.Contains(body, "  - second limitation") {
		t.Fatalf("skipped status missing limitations:\n%s", body)
	}
}
