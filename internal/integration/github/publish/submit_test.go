package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aresowj/minao/internal/integration/github/intake"
	"github.com/aresowj/minao/internal/review"
)

const testRepo = "example/minao"

type fakeReview struct {
	ID       int64
	Login    string
	State    string
	Body     string
	CommitID string
}

type fakeFile struct {
	Filename string
	Status   string
	Patch    string
}

type recordedRequest struct {
	Method string
	Path   string
	Query  string
	Auth   string
	Body   []byte
}

type fakeGitHub struct {
	mu sync.Mutex

	server    *httptest.Server
	headSHA   string
	prAuthor  string
	prNumber  int
	commentID int64
	nextRevID int64

	requestedReviewers []string
	requestedTeams     []string

	reviews      []fakeReview
	reviewsPages [][]fakeReview

	files       []fakeFile
	filesStatus int

	reviewEventStatus    map[ReviewEvent]int
	reviewDefaultStatus  int
	reviewResponseAuthor string
	postReviewExtras     []fakeReview
	omitPostedReview     bool
	rejectWithComments   bool
	headAfterReviewPost  string
	headAfterReviewsPage string
	reviewsListStatus    int
	reviewSubmitStatus   int

	commentCreateStatus  int
	statusUpdateStatus   int
	reviewerRequestState int

	dismissStatus      int
	dismissStatusByID  map[int64]int
	dismissCalls       int
	dismissFailAfterID int64

	requests []recordedRequest
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{
		headSHA:              testHeadSHA,
		prAuthor:             "octocat",
		prNumber:             42,
		commentID:            987654,
		nextRevID:            987654,
		reviewEventStatus:    map[ReviewEvent]int{},
		reviewResponseAuthor: intake.ReviewBotLogin,
		dismissStatusByID:    map[int64]int{},
	}
	g.server = httptest.NewServer(http.HandlerFunc(g.handle))
	t.Cleanup(g.server.Close)
	return g
}

func (g *fakeGitHub) update(fn func(*fakeGitHub)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

func (g *fakeGitHub) client(t *testing.T, maxAttempts int) *intake.Client {
	t.Helper()
	return newPublishTestClient(t, g.server, maxAttempts)
}

func (g *fakeGitHub) record(r *http.Request, raw []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, recordedRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Query:  r.URL.RawQuery,
		Auth:   r.Header.Get("Authorization"),
		Body:   append([]byte(nil), raw...),
	})
}

func (g *fakeGitHub) requestSnapshot() []recordedRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]recordedRequest, len(g.requests))
	for i := range g.requests {
		out[i] = g.requests[i]
		out[i].Body = append([]byte(nil), g.requests[i].Body...)
	}
	return out
}

func (g *fakeGitHub) clearRequests() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = nil
}

func filterRequests(requests []recordedRequest, method, pathSuffix string) []recordedRequest {
	var out []recordedRequest
	for _, req := range requests {
		if method != "" && req.Method != method {
			continue
		}
		if pathSuffix != "" && !strings.HasSuffix(req.Path, pathSuffix) {
			continue
		}
		out = append(out, req)
	}
	return out
}

func (g *fakeGitHub) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	g.record(r, raw)
	prefix := "/repos/" + testRepo
	path := r.URL.Path

	switch {
	case r.Method == http.MethodGet && path == prefix+"/pulls/42":
		g.mu.Lock()
		head := g.headSHA
		author := g.prAuthor
		number := g.prNumber
		requested := append([]string(nil), g.requestedReviewers...)
		teams := append([]string(nil), g.requestedTeams...)
		g.mu.Unlock()
		var reviewers []map[string]any
		for _, login := range requested {
			reviewers = append(reviewers, map[string]any{"login": login})
		}
		var requestedTeams []map[string]any
		for _, slug := range teams {
			requestedTeams = append(requestedTeams, map[string]any{"slug": slug})
		}
		payload := map[string]any{
			"number":              number,
			"user":                map[string]any{"login": author},
			"head":                map[string]any{"sha": head},
			"requested_reviewers": reviewers,
			"requested_teams":     requestedTeams,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)

	case r.Method == http.MethodPost && path == prefix+"/pulls/42/reviews":
		var body struct {
			Body     string            `json:"body"`
			Event    ReviewEvent       `json:"event"`
			CommitID string            `json:"commit_id"`
			Comments []json.RawMessage `json:"comments"`
		}
		_ = json.Unmarshal(raw, &body)
		g.mu.Lock()
		status := 0
		if g.reviewSubmitStatus != 0 {
			status = g.reviewSubmitStatus
		} else if s := g.reviewEventStatus[body.Event]; s != 0 {
			status = s
		} else if g.reviewDefaultStatus != 0 {
			status = g.reviewDefaultStatus
		} else if g.rejectWithComments && len(body.Comments) > 0 {
			status = http.StatusUnprocessableEntity
		}
		author := g.reviewResponseAuthor
		id := g.nextRevID
		if status == 0 {
			state := "COMMENTED"
			switch body.Event {
			case EventApprove:
				state = "APPROVED"
			case EventRequestChanges:
				state = "CHANGES_REQUESTED"
			}
			if !g.omitPostedReview {
				g.reviews = append(g.reviews, fakeReview{
					ID: id, Login: author, State: state, Body: body.Body, CommitID: body.CommitID,
				})
			}
			g.reviews = append(g.reviews, g.postReviewExtras...)
			g.postReviewExtras = nil
			if g.headAfterReviewPost != "" {
				g.headSHA = g.headAfterReviewPost
			}
		}
		g.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"simulated review rejection"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":   id,
			"user": map[string]any{"login": author},
		})

	case r.Method == http.MethodGet && path == prefix+"/pulls/42/reviews":
		g.mu.Lock()
		listStatus := g.reviewsListStatus
		pages := make([][]fakeReview, len(g.reviewsPages))
		for i := range g.reviewsPages {
			pages[i] = append([]fakeReview(nil), g.reviewsPages[i]...)
		}
		single := append([]fakeReview(nil), g.reviews...)
		headAfterPage := g.headAfterReviewsPage
		g.mu.Unlock()
		if listStatus != 0 {
			w.WriteHeader(listStatus)
			_, _ = w.Write([]byte(`{"message":"simulated list failure"}`))
			return
		}
		if len(pages) == 0 {
			pages = [][]fakeReview{single}
		}
		page := 1
		if value := r.URL.Query().Get("page"); value != "" {
			if parsed, err := strconv.Atoi(value); err == nil && parsed > 0 {
				page = parsed
			}
		}
		index := page - 1
		if index < 0 || index >= len(pages) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
			return
		}
		if page < len(pages) {
			next := fmt.Sprintf("<%s%s?per_page=100&page=%d>; rel=\"next\"", g.server.URL, path, page+1)
			w.Header().Set("Link", next)
		}
		if page == 1 && headAfterPage != "" {
			g.mu.Lock()
			g.headSHA = headAfterPage
			g.mu.Unlock()
		}
		var out []map[string]any
		for _, rev := range pages[index] {
			out = append(out, map[string]any{
				"id":        rev.ID,
				"user":      map[string]any{"login": rev.Login},
				"state":     rev.State,
				"body":      rev.Body,
				"commit_id": rev.CommitID,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)

	case r.Method == http.MethodPut && strings.HasPrefix(path, prefix+"/pulls/42/reviews/") && strings.HasSuffix(path, "/dismissals"):
		rest := strings.TrimPrefix(path, prefix+"/pulls/42/reviews/")
		idPart := strings.TrimSuffix(rest, "/dismissals")
		id, _ := strconv.ParseInt(idPart, 10, 64)
		g.mu.Lock()
		status := g.dismissStatus
		if s := g.dismissStatusByID[id]; s != 0 {
			status = s
		}
		if status == 0 && g.dismissFailAfterID != 0 && id >= g.dismissFailAfterID {
			status = http.StatusForbidden
		}
		g.dismissCalls++
		g.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"simulated dismissal failure"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))

	case r.Method == http.MethodPost && path == prefix+"/issues/42/comments":
		g.mu.Lock()
		status := g.commentCreateStatus
		id := g.commentID
		g.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"simulated comment create failure"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id})

	case r.Method == http.MethodPatch && strings.HasPrefix(path, prefix+"/issues/comments/"):
		g.mu.Lock()
		status := g.statusUpdateStatus
		g.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"simulated status update failure"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))

	case r.Method == http.MethodGet && path == prefix+"/pulls/42/files":
		g.mu.Lock()
		filesStatus := g.filesStatus
		files := append([]fakeFile(nil), g.files...)
		g.mu.Unlock()
		if filesStatus != 0 {
			w.WriteHeader(filesStatus)
			_, _ = w.Write([]byte(`{"message":"simulated files failure"}`))
			return
		}
		out := make([]map[string]any, 0, len(files))
		for _, file := range files {
			out = append(out, map[string]any{
				"filename": file.Filename,
				"status":   file.Status,
				"patch":    file.Patch,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)

	case r.Method == http.MethodPost && path == prefix+"/pulls/42/requested_reviewers":
		g.mu.Lock()
		status := g.reviewerRequestState
		g.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message":"simulated reviewer request failure"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":42}`))

	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

func newTestPublisher(t *testing.T, g *fakeGitHub, opts PublisherOptions) *Publisher {
	t.Helper()
	if opts.Client == nil {
		opts.Client = g.client(t, 0)
	}
	if opts.Repository == "" {
		opts.Repository = testRepo
	}
	if opts.PRNumber == 0 {
		opts.PRNumber = 42
	}
	if opts.ExpectedHeadSHA == "" {
		opts.ExpectedHeadSHA = testHeadSHA
	}
	if opts.Metadata.Provider == "" {
		opts.Metadata = RunMetadata{Provider: "deepseek", Harness: "opencode", Model: "flash", Effort: "high", WorkflowRunURL: "https://github.com/example/minao/actions/runs/7"}
	}
	p, err := NewPublisher(opts)
	if err != nil {
		t.Fatalf("NewPublisher() error: %v", err)
	}
	return p
}

func validReviewRequest() review.ReviewRequest {
	return review.ReviewRequest{
		ID:           "req-1",
		Repository:   testRepo,
		Subject:      "PR #42",
		Instructions: "Review the changed code.",
	}
}

func completedResult(verdict review.Verdict, markdown string) review.ReviewResult {
	return review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  verdict,
		Summary:  markdown,
		Markdown: markdown,
		Attempts: []review.Attempt{{Backend: "test", Status: review.StatusCompleted}},
	}
}

func TestNormalizeReviewEventAndEventForVerdict(t *testing.T) {
	for _, raw := range []string{"APPROVE", "comment", " Request_Changes "} {
		if _, err := NormalizeReviewEvent(raw); err != nil {
			t.Errorf("NormalizeReviewEvent(%q) error: %v", raw, err)
		}
	}
	if _, err := NormalizeReviewEvent("DISMISS"); err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("invalid event error = %v", err)
	}
	if EventForVerdict(review.VerdictPass) != EventApprove ||
		EventForVerdict(review.VerdictChangesRequested) != EventRequestChanges ||
		EventForVerdict(review.VerdictComment) != EventComment ||
		EventForVerdict("bogus") != EventComment {
		t.Fatal("unexpected verdict mapping")
	}
}

func TestSubmitReviewRejectsHeadMismatchAndInvalidInput(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.headSHA = "4444444444444444444444444444444444444444" })
	client := g.client(t, 0)
	out, err := SubmitReview(context.Background(), client, SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       "body",
		Event:      EventRequestChanges,
	})
	if err == nil || !errors.Is(err, ErrHeadMoved) || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("head mismatch error = %v, outcome=%+v", err, out)
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 0 {
		t.Fatalf("review POSTs = %d, want 0 on head mismatch", got)
	}
	g.clearRequests()
	invalidCases := []SubmitRequest{
		{Repository: testRepo, PRNumber: 0, HeadSHA: testHeadSHA, Event: EventComment},
		{Repository: "bad", PRNumber: 42, HeadSHA: testHeadSHA, Event: EventComment},
		{Repository: testRepo, PRNumber: 42, HeadSHA: "short", Event: EventComment},
		{Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Event: "BAD"},
		{Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Event: EventComment, MaxBytes: -1},
	}
	for _, req := range invalidCases {
		if _, err := SubmitReview(context.Background(), client, req); err == nil || !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, review.ErrInvalidRequest) {
			t.Errorf("SubmitReview(%+v) error = %v", req, err)
		}
	}
	if _, err := SubmitReview(context.Background(), nil, SubmitRequest{Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Event: EventComment}); err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("nil client error = %v", err)
	}
	if len(g.requestSnapshot()) != 0 {
		t.Fatalf("invalid inputs made requests: %+v", g.requestSnapshot())
	}
}

func TestSubmitReviewSubmitsExactPayloadAndTruncates(t *testing.T) {
	g := newFakeGitHub(t)
	client := g.client(t, 0)
	large := strings.Repeat("x", MaxReviewBytes+25)
	out, err := SubmitReview(context.Background(), client, SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       large,
		Event:      EventRequestChanges,
	})
	if err != nil {
		t.Fatalf("SubmitReview() error: %v", err)
	}
	if !out.Truncated || out.RequestedEvent != EventRequestChanges || out.SubmittedEvent != EventRequestChanges ||
		out.ReviewID != 987654 || out.Author != intake.ReviewBotLogin || out.Fallback {
		t.Fatalf("outcome = %+v", out)
	}
	requests := g.requestSnapshot()
	posts := filterRequests(requests, http.MethodPost, "/reviews")
	if len(posts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(posts))
	}
	var payload struct {
		Body     string      `json:"body"`
		Event    ReviewEvent `json:"event"`
		CommitID string      `json:"commit_id"`
	}
	if err := json.Unmarshal(posts[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Event != EventRequestChanges || payload.CommitID != testHeadSHA {
		t.Fatalf("payload event=%q commit_id=%q", payload.Event, payload.CommitID)
	}
	if !IsMinaoOwnedReviewBody(payload.Body) || strings.Count(payload.Body, ReviewOwnershipMarker) != 1 {
		t.Fatalf("review body missing single ownership marker: %q", payload.Body)
	}
	if len(payload.Body) != MaxReviewBytes+len(TruncatedReviewNotice) || !strings.HasSuffix(payload.Body, TruncatedReviewNotice) {
		t.Fatalf("truncated body length = %d, suffix ok=%v", len(payload.Body), strings.HasSuffix(payload.Body, TruncatedReviewNotice))
	}
	if strings.Contains(payload.Body, "ai-review-sha") {
		t.Fatal("review payload must never contain the status stamp")
	}
	if posts[0].Path != "/repos/example/minao/pulls/42/reviews" {
		t.Fatalf("review path = %q", posts[0].Path)
	}
	// A small body is not truncated and keeps HTML characters unescaped on the wire.
	g.clearRequests()
	sha256Head := strings.Repeat("a", 64)
	g.update(func(g *fakeGitHub) { g.headSHA = sha256Head })
	small := "Review verdict: APPROVE <b>"
	out, err = SubmitReview(context.Background(), client, SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    sha256Head,
		Body:       small,
		Event:      EventComment,
	})
	if err != nil {
		t.Fatalf("second SubmitReview() error: %v", err)
	}
	if out.Truncated || out.SubmittedEvent != EventComment {
		t.Fatalf("second outcome = %+v", out)
	}
	posts = filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 1 || !strings.Contains(string(posts[0].Body), small) {
		t.Fatalf("small review wire payload = %s", posts[0].Body)
	}
}

func TestSubmitReviewFallsBackToCommentOnRejectedEvent(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.reviewEventStatus[EventRequestChanges] = http.StatusUnprocessableEntity
	})
	client := g.client(t, 0)
	out, err := SubmitReview(context.Background(), client, SubmitRequest{
		Repository: testRepo,
		PRNumber:   42,
		HeadSHA:    testHeadSHA,
		Body:       "Blocking findings",
		Event:      EventRequestChanges,
	})
	if err != nil {
		t.Fatalf("SubmitReview() error: %v", err)
	}
	if !out.Fallback || out.RequestedEvent != EventRequestChanges || out.SubmittedEvent != EventComment {
		t.Fatalf("outcome = %+v", out)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
	if len(posts) != 2 {
		t.Fatalf("review POSTs = %d, want 2 (original + COMMENT fallback)", len(posts))
	}
	var first, second struct {
		Event    ReviewEvent `json:"event"`
		Body     string      `json:"body"`
		CommitID string      `json:"commit_id"`
	}
	if err := json.Unmarshal(posts[0].Body, &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(posts[1].Body, &second); err != nil {
		t.Fatal(err)
	}
	if first.Event != EventRequestChanges || second.Event != EventComment ||
		first.CommitID != testHeadSHA || second.CommitID != testHeadSHA {
		t.Fatalf("fallback payloads = %+v / %+v", first, second)
	}
	if first.Body == second.Body || strings.Contains(second.Body, "Review verdict: REQUEST_CHANGES") ||
		!strings.HasSuffix(second.Body, "Review verdict: COMMENT") ||
		!strings.Contains(second.Body, fallbackEventLimitation(EventRequestChanges, EventComment)) {
		t.Fatalf("fallback body did not reflect COMMENT: first=%q second=%q", first.Body, second.Body)
	}
}

func TestSubmitReviewDoesNotReplayAmbiguousOrPermissionFailures(t *testing.T) {
	t.Run("server error is ambiguous", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.reviewSubmitStatus = http.StatusServiceUnavailable })
		client := g.client(t, 3)
		out, err := SubmitReview(context.Background(), client, SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Body: "body", Event: EventRequestChanges,
		})
		if err == nil || !errors.Is(err, ErrAmbiguousSubmission) || !errors.Is(err, review.ErrPublish) {
			t.Fatalf("error = %v, outcome=%+v", err, out)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
			t.Fatalf("review POSTs = %d, want 1", got)
		}
	})
	t.Run("forbidden is not replayed or downgraded", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.reviewSubmitStatus = http.StatusForbidden })
		out, err := SubmitReview(context.Background(), g.client(t, 3), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Body: "body", Event: EventRequestChanges,
		})
		if err == nil || errors.Is(err, ErrAmbiguousSubmission) || errors.Is(err, ErrReviewRejected) {
			t.Fatalf("error = %v, outcome=%+v", err, out)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
			t.Fatalf("review POSTs = %d, want 1", got)
		}
	})
	t.Run("both original and fallback rejected", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviewEventStatus[EventRequestChanges] = http.StatusUnprocessableEntity
			g.reviewEventStatus[EventComment] = http.StatusUnprocessableEntity
		})
		out, err := SubmitReview(context.Background(), g.client(t, 3), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Body: "body", Event: EventRequestChanges,
		})
		if err == nil || !errors.Is(err, ErrReviewRejected) || !errors.Is(err, review.ErrPublish) {
			t.Fatalf("error = %v, outcome=%+v", err, out)
		}
		if out.SubmittedEvent != EventComment {
			t.Fatalf("outcome = %+v", out)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 2 {
			t.Fatalf("review POSTs = %d, want 2", got)
		}
	})
	t.Run("comment rejection is not retried", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.reviewEventStatus[EventComment] = http.StatusUnprocessableEntity })
		_, err := SubmitReview(context.Background(), g.client(t, 3), SubmitRequest{
			Repository: testRepo, PRNumber: 42, HeadSHA: testHeadSHA, Body: "body", Event: EventComment,
		})
		if err == nil {
			t.Fatal("rejected COMMENT must error")
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
			t.Fatalf("review POSTs = %d, want 1", got)
		}
	})
}

func TestDismissSupersededRestrictsToBotAndPaginates(t *testing.T) {
	g := newFakeGitHub(t)
	oldSHA := strings.Repeat("1", 40)
	secondSHA := strings.Repeat("2", 40)
	g.update(func(g *fakeGitHub) {
		g.reviewsPages = [][]fakeReview{
			{
				{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking", CommitID: oldSHA},
				{ID: 222, Login: "human-reviewer", State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nforged", CommitID: oldSHA},
				{ID: 333, Login: intake.ReviewBotLogin, State: "APPROVED", Body: ReviewOwnershipMarker + "\napproved", CommitID: oldSHA},
				{ID: 555, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: "other workflow blocking review", CommitID: oldSHA},
				{ID: 666, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: "", CommitID: oldSHA},
			},
			{
				{ID: 444, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking two", CommitID: secondSHA},
				{ID: 777, Login: intake.ReviewBotLogin, State: "APPROVED", Body: ReviewOwnershipMarker + "\napproving", CommitID: testHeadSHA},
			},
		}
	})
	client := g.client(t, 0)
	dismissOpts := DismissOptions{ApprovingReviewID: 777, HeadSHA: testHeadSHA}
	out, err := DismissSuperseded(context.Background(), client, testRepo, 42, intake.ReviewBotLogin, dismissOpts)
	if err != nil {
		t.Fatalf("DismissSuperseded() error: %v", err)
	}
	if out.Dismissed != 2 || len(out.ReviewIDs) != 2 || out.ReviewIDs[0] != 111 || out.ReviewIDs[1] != 444 {
		t.Fatalf("outcome = %+v", out)
	}
	requests := g.requestSnapshot()
	gets := filterRequests(requests, http.MethodGet, "/reviews")
	if len(gets) != 2 {
		t.Fatalf("review list GETs = %d, want 2 pages", len(gets))
	}
	puts := filterRequests(requests, http.MethodPut, "/dismissals")
	if len(puts) != 2 {
		t.Fatalf("dismissal PUTs = %d, want 2", len(puts))
	}
	if puts[0].Path != "/repos/example/minao/pulls/42/reviews/111/dismissals" ||
		puts[1].Path != "/repos/example/minao/pulls/42/reviews/444/dismissals" {
		t.Fatalf("dismissal paths = %s, %s", puts[0].Path, puts[1].Path)
	}
	var payload struct {
		Message string `json:"message"`
		Event   string `json:"event"`
	}
	if err := json.Unmarshal(puts[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Message != dismissalMessage || payload.Event != "DISMISS" {
		t.Fatalf("dismissal payload = %+v", payload)
	}
	if puts[0].Auth != "Bearer test-token" {
		t.Fatalf("auth = %q", puts[0].Auth)
	}
	if strings.Contains(string(puts[0].Body), "human-reviewer") || strings.Contains(string(puts[0].Body), "333") {
		t.Fatal("unexpected dismissal body")
	}

	g.clearRequests()
	for _, reviewer := range []string{"", "human-reviewer", "octocat"} {
		_, err := DismissSuperseded(context.Background(), client, testRepo, 42, reviewer)
		if err == nil || !errors.Is(err, ErrUntrustedReviewer) {
			t.Errorf("reviewer %q error = %v, want ErrUntrustedReviewer", reviewer, err)
		}
	}
	if len(g.requestSnapshot()) != 0 {
		t.Fatalf("untrusted reviewers made requests: %+v", g.requestSnapshot())
	}
	if _, err := DismissSuperseded(context.Background(), nil, testRepo, 42, intake.ReviewBotLogin); err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil client error = %v", err)
	}
	if _, err := DismissSuperseded(context.Background(), client, "bad", 42, intake.ReviewBotLogin); err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad repo error = %v", err)
	}
	if _, err := DismissSuperseded(context.Background(), client, testRepo, 0, intake.ReviewBotLogin); err == nil || !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("bad PR error = %v", err)
	}
}

func TestDismissSupersededFailures(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.reviewsListStatus = http.StatusInternalServerError })
	_, err := DismissSuperseded(context.Background(), g.client(t, 3), testRepo, 42, intake.ReviewBotLogin,
		DismissOptions{ApprovingReviewID: 777, HeadSHA: testHeadSHA})
	if err == nil || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("list failure error = %v", err)
	}

	g2 := newFakeGitHub(t)
	oldSHA := strings.Repeat("1", 40)
	g2.update(func(g *fakeGitHub) {
		g2.reviews = []fakeReview{
			{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking", CommitID: oldSHA},
			{ID: 444, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking two", CommitID: oldSHA},
			{ID: 777, Login: intake.ReviewBotLogin, State: "APPROVED", Body: ReviewOwnershipMarker + "\napproving", CommitID: testHeadSHA},
		}
		g2.dismissStatusByID[444] = http.StatusForbidden
	})
	out, err := DismissSuperseded(context.Background(), g2.client(t, 0), testRepo, 42, intake.ReviewBotLogin,
		DismissOptions{ApprovingReviewID: 777, HeadSHA: testHeadSHA})
	if err == nil || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("dismiss failure error = %v", err)
	}
	if out.Dismissed != 1 || len(out.ReviewIDs) != 1 || out.ReviewIDs[0] != 111 {
		t.Fatalf("partial dismiss outcome = %+v", out)
	}
}

func TestPublisherLifecycleStatusSubmissionAndStamping(t *testing.T) {
	g := newFakeGitHub(t)
	p := newTestPublisher(t, g, PublisherOptions{})
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	if p.Handle().CommentID != 987654 {
		t.Fatalf("handle after start = %+v", p.Handle())
	}
	result := completedResult(review.VerdictChangesRequested, "Blocking finding")
	original := result
	outcome, err := p.PublishWithOutcome(ctx, validReviewRequest(), result)
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if !outcome.ReviewSubmitted || !outcome.StatusUpdated || outcome.StatusUpdated != true ||
		outcome.RequestedEvent != EventRequestChanges || outcome.SubmittedEvent != EventRequestChanges ||
		outcome.Fallback || outcome.Dismissed != 0 || outcome.ReviewID != 987654 || outcome.Author != intake.ReviewBotLogin {
		t.Fatalf("outcome = %+v", outcome)
	}
	if fmt.Sprintf("%+v", outcome.ReviewResult) != fmt.Sprintf("%+v", original.Normalize()) {
		t.Fatalf("published result changed: %+v vs normalized %+v", outcome.ReviewResult, original.Normalize())
	}
	if fmt.Sprintf("%+v", result) != fmt.Sprintf("%+v", original) {
		t.Fatalf("Publish mutated input result: %+v", result)
	}
	requests := g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/issues/42/comments")) != 1 {
		t.Fatalf("status comment creates = %d, want 1", len(filterRequests(requests, http.MethodPost, "/issues/42/comments")))
	}
	if len(filterRequests(requests, http.MethodPatch, "/issues/comments/987654")) != 1 {
		t.Fatalf("status comment patches = %d, want 1", len(filterRequests(requests, http.MethodPatch, "/issues/comments/987654")))
	}
	reviewPosts := filterRequests(requests, http.MethodPost, "/reviews")
	if len(reviewPosts) != 1 {
		t.Fatalf("review POSTs = %d, want 1", len(reviewPosts))
	}
	var reviewPayload struct {
		Body  string      `json:"body"`
		Event ReviewEvent `json:"event"`
	}
	if err := json.Unmarshal(reviewPosts[0].Body, &reviewPayload); err != nil {
		t.Fatal(err)
	}
	if reviewPayload.Event != EventRequestChanges || !strings.Contains(reviewPayload.Body, "Blocking finding") ||
		!strings.HasSuffix(reviewPayload.Body, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("review payload = %+v", reviewPayload)
	}
	if len(filterRequests(requests, http.MethodGet, "/reviews")) != 0 {
		t.Fatal("REQUEST_CHANGES success must not dismiss stale reviews")
	}
	statusPatch := filterRequests(requests, http.MethodPatch, "/issues/comments/987654")[0]
	body := decodeBodyField(t, statusPatch.Body)
	for _, want := range []string{
		"✅ **AI PR Review Completed**",
		"- **Review verdict:** REQUEST_CHANGES",
		"https://github.com/example/minao/actions/runs/7",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status body missing %q:\n%s", want, body)
		}
	}
	stamp := intake.FormatReviewStamp(testHeadSHA)
	if !strings.HasSuffix(body, stamp+"\n") || strings.Count(body, "ai-review-sha") != 1 {
		t.Fatalf("status stamp invalid len=%d:\n%s", len(body), body)
	}
	if strings.Contains(body, "- **Submitted review event:**") {
		t.Fatalf("without fallback the status must not mention submitted event:\n%s", body)
	}
}

func TestPublisherFallbackCommentDismissesStaleAndStamps(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.reviewEventStatus[EventRequestChanges] = http.StatusUnprocessableEntity
		g.reviews = []fakeReview{
			{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nold blocker"},
			{ID: 222, Login: "human-reviewer", State: "CHANGES_REQUESTED"},
		}
	})
	p := newTestPublisher(t, g, PublisherOptions{})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictChangesRequested, "Findings"))
	if err != nil {
		t.Fatalf("PublishWithOutcome() error: %v", err)
	}
	if !outcome.ReviewSubmitted || !outcome.Fallback || outcome.RequestedEvent != EventRequestChanges ||
		outcome.SubmittedEvent != EventComment || outcome.Dismissed != 0 || outcome.DismissalFailed {
		t.Fatalf("outcome = %+v", outcome)
	}
	requests := g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/reviews")) != 2 {
		t.Fatalf("review POSTs = %d, want 2", len(filterRequests(requests, http.MethodPost, "/reviews")))
	}
	if len(filterRequests(requests, http.MethodGet, "/reviews")) != 0 {
		t.Fatal("COMMENT fallback must not look up or clear prior blockers")
	}
	if len(filterRequests(requests, http.MethodPut, "/dismissals")) != 0 {
		t.Fatal("COMMENT fallback must not dismiss stale reviews")
	}
	status := filterRequests(requests, http.MethodPost, "/issues/42/comments")
	if len(status) != 1 {
		t.Fatalf("status creates = %d", len(status))
	}
	body := decodeBodyField(t, status[0].Body)
	for _, want := range []string{
		"- **Review verdict:** REQUEST_CHANGES",
		"- **Submitted review event:** COMMENT (GitHub did not accept REQUEST_CHANGES).",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Cleared") || strings.Contains(body, "Previous AI verdict") {
		t.Fatalf("fallback status must not claim blockers were cleared:\n%s", body)
	}
	if !strings.HasSuffix(body, intake.FormatReviewStamp(testHeadSHA)+"\n") {
		t.Fatal("successful fallback submission must still stamp the reviewed SHA")
	}
}

func TestPublisherSubmissionFailureUpdatesStatusWithoutStamp(t *testing.T) {
	t.Run("rejected event and fallback", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviewEventStatus[EventRequestChanges] = http.StatusUnprocessableEntity
			g.reviewEventStatus[EventComment] = http.StatusUnprocessableEntity
		})
		p := newTestPublisher(t, g, PublisherOptions{})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictChangesRequested, "Findings"))
		if err == nil || !errors.Is(err, ErrReviewRejected) || !errors.Is(err, review.ErrPublish) {
			t.Fatalf("error = %v", err)
		}
		var partial *PartialError
		if !errors.As(err, &partial) || partial.Stage != StageReview {
			t.Fatalf("partial error = %#v", err)
		}
		if outcome.ReviewSubmitted || !outcome.StatusUpdated || outcome.RequestedEvent != EventRequestChanges || outcome.SubmittedEvent != EventComment {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")) != 2 {
			t.Fatalf("review POSTs = %d, want 2", len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")))
		}
		status := filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")
		if len(status) != 1 {
			t.Fatalf("status creates = %d, want 1", len(status))
		}
		body := decodeBodyField(t, status[0].Body)
		for _, want := range []string{
			"❌ **AI PR Review Failed to Submit**",
			"- **Review verdict:** REQUEST_CHANGES",
			"- **Submitted review event:** COMMENT (submission failed)",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("failure status missing %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "ai-review-sha") {
			t.Fatal("failed submission must not stamp the reviewed SHA")
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("failed submission must not dismiss stale reviews")
		}
	})

	t.Run("head moved", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.headSHA = "4444444444444444444444444444444444444444" })
		p := newTestPublisher(t, g, PublisherOptions{})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictChangesRequested, "Findings"))
		if err == nil || !errors.Is(err, ErrHeadMoved) {
			t.Fatalf("error = %v", err)
		}
		if outcome.ReviewSubmitted || !outcome.StatusUpdated {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")) != 0 {
			t.Fatal("head mismatch must not submit a review")
		}
		status := filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")
		if len(status) != 1 {
			t.Fatalf("status creates = %d, want 1", len(status))
		}
		body := decodeBodyField(t, status[0].Body)
		if !strings.Contains(body, "- **Review verdict:** REQUEST_CHANGES") ||
			!strings.Contains(body, "PR head moved from the reviewed commit") ||
			strings.Contains(body, "ai-review-sha") {
			t.Fatalf("head-moved status:\n%s", body)
		}
	})
}

func TestPublisherAmbiguousSubmissionNoReplayNoStamp(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.reviewSubmitStatus = http.StatusServiceUnavailable })
	p := newTestPublisher(t, g, PublisherOptions{})
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictChangesRequested, "Findings"))
	if err == nil || !errors.Is(err, ErrAmbiguousSubmission) || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("error = %v, outcome=%+v", err, outcome)
	}
	if outcome.ReviewSubmitted || !outcome.StatusUpdated {
		t.Fatalf("outcome = %+v", outcome)
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
		t.Fatalf("review POSTs = %d, want 1 (no blind replay)", got)
	}
	status := filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")
	if len(status) != 1 {
		t.Fatalf("status creates = %d", len(status))
	}
	body := decodeBodyField(t, status[0].Body)
	if strings.Contains(body, "ai-review-sha") || !strings.Contains(body, "- **Review verdict:** REQUEST_CHANGES") {
		t.Fatalf("ambiguous failure status:\n%s", body)
	}
}

func TestPublisherDismissalFailurePreservesSubmittedReview(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking", CommitID: strings.Repeat("1", 40)}}
		g.dismissStatus = http.StatusForbidden
	})
	p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictPass, "Looks good"))
	if err == nil || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("error = %v", err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || partial.Stage != StageDismissal {
		t.Fatalf("partial error = %#v", err)
	}
	if !outcome.ReviewSubmitted || !outcome.StatusUpdated || !outcome.DismissalFailed || outcome.Dismissed != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	requests := g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/issues/42/comments")) != 1 {
		t.Fatal("status must remain one comment")
	}
	patches := filterRequests(requests, http.MethodPatch, "/issues/comments/987654")
	if len(patches) != 1 {
		t.Fatalf("status patches = %d, want 1", len(patches))
	}
	body := decodeBodyField(t, patches[0].Body)
	if !strings.Contains(body, "- **Review verdict:** APPROVE") ||
		!strings.Contains(body, "Could not clear stale changes-requested reviews; manual dismissal may be required.") {
		t.Fatalf("dismissal failure status:\n%s", body)
	}
	if !strings.HasSuffix(body, intake.FormatReviewStamp(testHeadSHA)+"\n") {
		t.Fatal("successful review submission must be stamped even when dismissal fails")
	}
}

func TestPublisherHumanReviewersPartialErrorPreservesAIResult(t *testing.T) {
	t.Run("self review failure keeps requested user and AI stamp", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.prAuthor = "author" })
		p := newTestPublisher(t, g, PublisherOptions{Reviewers: []string{"@author", "@alice", "@example/team-a"}})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictComment, "Non-blocking"))
		if err == nil || !errors.Is(err, ErrSelfReview) {
			t.Fatalf("error = %v", err)
		}
		var partial *PartialError
		if !errors.As(err, &partial) || partial.Stage != StageHumanReviewers {
			t.Fatalf("partial error = %#v", err)
		}
		if !outcome.ReviewSubmitted || !outcome.StatusUpdated || outcome.Humans == nil {
			t.Fatalf("outcome lost AI result: %+v", outcome)
		}
		humans := outcome.Humans
		if !humans.Published || len(humans.RequestedReviewers) != 1 || humans.RequestedReviewers[0] != "alice" ||
			len(humans.RequestedTeams) != 1 || humans.RequestedTeams[0] != "team-a" {
			t.Fatalf("human outcome = %+v", humans)
		}
		if len(humans.Failures) != 1 || humans.Failures[0].Target != "@author" {
			t.Fatalf("human failures = %+v", humans.Failures)
		}
		requests := g.requestSnapshot()
		reviewerPosts := filterRequests(requests, http.MethodPost, "/requested_reviewers")
		if len(reviewerPosts) != 1 {
			t.Fatalf("reviewer POSTs = %d, want 1", len(reviewerPosts))
		}
		var payload struct {
			Reviewers     []string `json:"reviewers"`
			TeamReviewers []string `json:"team_reviewers"`
		}
		if err := json.Unmarshal(reviewerPosts[0].Body, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Reviewers) != 1 || payload.Reviewers[0] != "alice" ||
			len(payload.TeamReviewers) != 1 || payload.TeamReviewers[0] != "team-a" {
			t.Fatalf("reviewer payload = %+v", payload)
		}
		status := filterRequests(requests, http.MethodPost, "/issues/42/comments")
		if len(status) != 1 || !strings.HasSuffix(decodeBodyField(t, status[0].Body), intake.FormatReviewStamp(testHeadSHA)+"\n") {
			t.Fatal("AI status comment must be completed and stamped before human partial error")
		}
	})

	t.Run("permission failure is separate partial error", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.reviewerRequestState = http.StatusForbidden })
		p := newTestPublisher(t, g, PublisherOptions{Reviewers: []string{"@alice"}})
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), completedResult(review.VerdictComment, "Non-blocking"))
		if err == nil || !errors.Is(err, ErrRequestReviewers) || !errors.Is(err, review.ErrPublish) {
			t.Fatalf("error = %v", err)
		}
		var partial *PartialError
		if !errors.As(err, &partial) || partial.Stage != StageHumanReviewers || len(partial.Failures) != 1 {
			t.Fatalf("partial error = %#v", err)
		}
		if !outcome.ReviewSubmitted || !outcome.StatusUpdated || outcome.Humans == nil || outcome.Humans.Published {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(outcome.Humans.Failures) != 1 || outcome.Humans.Failures[0].Target != "@alice" {
			t.Fatalf("human failures = %+v", outcome.Humans.Failures)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")); got != 1 {
			t.Fatalf("reviewer POSTs = %d, want 1 (no retry)", got)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")); got != 1 {
			t.Fatalf("review POSTs = %d, want 1", got)
		}
	})
}

func TestPublisherFailedSkippedAndIncompleteResults(t *testing.T) {
	t.Run("failed result updates status only", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{})
		result := review.ReviewResult{Status: review.StatusFailed, Summary: "provider unavailable", Attempts: []review.Attempt{{Status: review.StatusFailed, Reason: "provider unavailable"}}}
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("failed result publish error: %v", err)
		}
		if outcome.ReviewSubmitted || !outcome.StatusUpdated {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")) != 0 {
			t.Fatal("failed result must not submit a review")
		}
		status := filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")
		if len(status) != 1 {
			t.Fatalf("status creates = %d", len(status))
		}
		body := decodeBodyField(t, status[0].Body)
		if !strings.Contains(body, "❌ **AI PR Review Failed**") || !strings.Contains(body, "provider unavailable") || strings.Contains(body, "ai-review-sha") {
			t.Fatalf("failed result status:\n%s", body)
		}
	})

	t.Run("skipped result updates status only", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{})
		result := review.ReviewResult{Status: review.StatusSkipped, Summary: "only lockfile changed"}
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("skipped result publish error: %v", err)
		}
		if outcome.ReviewSubmitted || !outcome.StatusUpdated {
			t.Fatalf("outcome = %+v", outcome)
		}
		body := decodeBodyField(t, filterRequests(g.requestSnapshot(), http.MethodPost, "/issues/42/comments")[0].Body)
		if !strings.Contains(body, "⚪ **AI PR Review skipped**") || !strings.Contains(body, "only lockfile changed") {
			t.Fatalf("skipped status:\n%s", body)
		}
	})

	t.Run("pass without attempts is downgraded to COMMENT", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{})
		result := review.ReviewResult{Status: review.StatusCompleted, Verdict: review.VerdictPass, Markdown: "Looks good"}
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if outcome.RequestedEvent != EventComment || outcome.SubmittedEvent != EventComment {
			t.Fatalf("unbacked pass was not downgraded: %+v", outcome)
		}
		if outcome.ReviewResult.Verdict != review.VerdictComment {
			t.Fatalf("normalized verdict = %q", outcome.ReviewResult.Verdict)
		}
	})

	t.Run("approved pass submits APPROVE only with explicit approval policy", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{ApprovalPolicy: ApprovalPolicyApprove})
		result := completedResult(review.VerdictPass, "Looks good")
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !outcome.ReviewResult.Approved() || outcome.RequestedEvent != EventApprove || outcome.SubmittedEvent != EventApprove {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("advisory default publishes pass as COMMENT without dismissing", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) {
			g.reviews = []fakeReview{{ID: 111, Login: intake.ReviewBotLogin, State: "CHANGES_REQUESTED", Body: ReviewOwnershipMarker + "\nblocking"}}
		})
		p := newTestPublisher(t, g, PublisherOptions{})
		result := completedResult(review.VerdictPass, "Review verdict: APPROVE")
		outcome, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if outcome.RequestedEvent != EventComment || outcome.SubmittedEvent != EventComment || outcome.Dismissed != 0 {
			t.Fatalf("outcome = %+v", outcome)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodGet, "/reviews")) != 0 ||
			len(filterRequests(g.requestSnapshot(), http.MethodPut, "/dismissals")) != 0 {
			t.Fatal("advisory COMMENT must not clear prior blockers")
		}
		posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/reviews")
		if len(posts) != 1 {
			t.Fatalf("review POSTs = %d", len(posts))
		}
		var payload struct {
			Body     string      `json:"body"`
			Event    ReviewEvent `json:"event"`
			CommitID string      `json:"commit_id"`
		}
		if err := json.Unmarshal(posts[0].Body, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Event != EventComment || payload.CommitID != testHeadSHA ||
			strings.Contains(payload.Body, "Review verdict: APPROVE") ||
			!strings.HasSuffix(payload.Body, "Review verdict: COMMENT") ||
			!strings.Contains(payload.Body, advisoryApprovalLimitation) {
			t.Fatalf("advisory payload = %+v", payload)
		}
	})

	t.Run("invalid finding and request fail before HTTP", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{})
		bad := review.ReviewResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Findings: []review.Finding{{Severity: "bogus", Location: review.Location{Path: "x"}, Description: "bad"}},
			Attempts: []review.Attempt{{Status: review.StatusCompleted}},
		}
		if _, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), bad); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("invalid result error = %v", err)
		}
		req := validReviewRequest()
		req.Instructions = ""
		if _, err := p.PublishWithOutcome(context.Background(), req, completedResult(review.VerdictComment, "ok")); err == nil || !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("invalid request error = %v", err)
		}
		if len(g.requestSnapshot()) != 0 {
			t.Fatalf("validation made requests: %+v", g.requestSnapshot())
		}
	})

	t.Run("failed result does not request humans", func(t *testing.T) {
		g := newFakeGitHub(t)
		p := newTestPublisher(t, g, PublisherOptions{Reviewers: []string{"@alice"}})
		result := review.ReviewResult{Status: review.StatusFailed, Summary: "down", Attempts: []review.Attempt{{Status: review.StatusFailed}}}
		if _, err := p.PublishWithOutcome(context.Background(), validReviewRequest(), result); err != nil {
			t.Fatal(err)
		}
		if len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")) != 0 {
			t.Fatal("human reviewers must not be requested for a failed review result")
		}
	})
}

func TestPublisherResumeCancelAndFinalizersShareOneComment(t *testing.T) {
	g := newFakeGitHub(t)
	p := newTestPublisher(t, g, PublisherOptions{})
	ctx := context.Background()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.Fail(ctx, 7, "harness crashed"); err != nil {
		t.Fatalf("Fail() error: %v", err)
	}
	if err := p.Cancel(ctx); err != nil {
		t.Fatalf("Cancel() error: %v", err)
	}
	if err := p.Finalize(ctx, StatusReport{Kind: StatusHandedOff}, ""); err != nil {
		t.Fatalf("Finalize(handoff) error: %v", err)
	}
	requests := g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/issues/42/comments")) != 1 {
		t.Fatalf("status creates = %d, want 1", len(filterRequests(requests, http.MethodPost, "/issues/42/comments")))
	}
	patches := filterRequests(requests, http.MethodPatch, "/issues/comments/987654")
	if len(patches) != 3 {
		t.Fatalf("status patches = %d, want 3", len(patches))
	}
	failedBody := decodeBodyField(t, patches[0].Body)
	if !strings.Contains(failedBody, "❌ **AI PR Review Failed** (exit code `7`)") || !strings.Contains(failedBody, "harness crashed") {
		t.Fatalf("failed status:\n%s", failedBody)
	}
	cancelBody := decodeBodyField(t, patches[1].Body)
	if !strings.Contains(cancelBody, "🚫 **AI PR Review Cancelled**") {
		t.Fatalf("cancel status:\n%s", cancelBody)
	}
	handoffBody := decodeBodyField(t, patches[2].Body)
	if !strings.Contains(handoffBody, "↪️ **AI PR Review handed off**") {
		t.Fatalf("handoff status:\n%s", handoffBody)
	}

	// A resumed publisher patches the same comment and never creates another.
	resumed := newTestPublisher(t, g, PublisherOptions{StatusHandle: p.Handle()})
	if err := resumed.Cancel(ctx); err != nil {
		t.Fatalf("resumed Cancel() error: %v", err)
	}
	requests = g.requestSnapshot()
	if len(filterRequests(requests, http.MethodPost, "/issues/42/comments")) != 1 {
		t.Fatal("resumed publisher created a second status comment")
	}
	if len(filterRequests(requests, http.MethodPatch, "/issues/comments/987654")) != 4 {
		t.Fatal("resumed publisher did not patch the tracked comment")
	}
}

func TestNewPublisherValidation(t *testing.T) {
	g := newFakeGitHub(t)
	client := g.client(t, 0)
	cases := []PublisherOptions{
		{Repository: testRepo, PRNumber: 42, ExpectedHeadSHA: testHeadSHA},
		{Client: client, Repository: "bad", PRNumber: 42, ExpectedHeadSHA: testHeadSHA},
		{Client: client, Repository: testRepo, PRNumber: 0, ExpectedHeadSHA: testHeadSHA},
		{Client: client, Repository: testRepo, PRNumber: 42, ExpectedHeadSHA: "short"},
		{Client: client, Repository: testRepo, PRNumber: 42, ExpectedHeadSHA: testHeadSHA, MaxReviewBytes: -1},
	}
	for _, opts := range cases {
		if _, err := NewPublisher(opts); err == nil || !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("NewPublisher(%+v) error = %v", opts, err)
		}
	}
	p := newTestPublisher(t, g, PublisherOptions{})
	var nilPublisher *Publisher
	if err := nilPublisher.Start(context.Background()); err == nil {
		t.Fatal("nil publisher Start must fail")
	}
	if p.Handle().CommentID != 0 {
		t.Fatalf("unexpected handle before publish: %+v", p.Handle())
	}
}
