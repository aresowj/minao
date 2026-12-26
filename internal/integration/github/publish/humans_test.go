package publish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/integration/github/intake"
	"github.com/aresowj/freshayes/internal/review"
)

func TestParseReviewer(t *testing.T) {
	user, err := ParseReviewer(" @alice-1 ")
	if err != nil {
		t.Fatalf("ParseReviewer user error: %v", err)
	}
	if user.Kind != ReviewerUser || user.Login != "alice-1" || user.Raw != "@alice-1" {
		t.Fatalf("user spec = %+v", user)
	}
	team, err := ParseReviewer("@Example/team_one-2")
	if err != nil {
		t.Fatalf("ParseReviewer team error: %v", err)
	}
	if team.Kind != ReviewerTeam || team.Org != "Example" || team.Team != "team_one-2" {
		t.Fatalf("team spec = %+v", team)
	}
	specs, err := ParseReviewers([]string{"@alice", "@example/core"})
	if err != nil || len(specs) != 2 || specs[1].Kind != ReviewerTeam {
		t.Fatalf("ParseReviewers = %+v, %v", specs, err)
	}
	for _, raw := range []string{
		"", "alice", "@", "@@alice", "@alice/bad/team", "@example/team name",
		"@-alice", "@alice-", "@al--ice", "@al ice", "@example/", "@/team",
		"@" + strings.Repeat("a", 40), "@example/" + strings.Repeat("t", 101),
	} {
		if _, err := ParseReviewer(raw); err == nil || !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, review.ErrInvalidRequest) {
			t.Errorf("ParseReviewer(%q) error = %v", raw, err)
		}
	}
	if _, err := ParseReviewers([]string{"@alice", "bad"}); err == nil {
		t.Fatal("ParseReviewers must reject invalid entries")
	}
}

func TestReviewerRequesterRequestsDeduplicatedExplicitReviewers(t *testing.T) {
	g := newFakeGitHub(t)
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client:     g.client(t, 3),
		Repository: testRepo,
		PRNumber:   42,
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := requester.Request(context.Background(), ReviewerRequest{
		Repository: testRepo,
		Reviewers:  []string{"@alice", "@example/team-one", "@alice", "@EXAMPLE/team-one"},
		Publish:    true,
		Trigger:    intake.TriggerManual,
	})
	if err != nil {
		t.Fatalf("Request() error: %v", err)
	}
	if !outcome.Published || len(outcome.RequestedReviewers) != 1 || outcome.RequestedReviewers[0] != "alice" ||
		len(outcome.RequestedTeams) != 1 || outcome.RequestedTeams[0] != "team-one" ||
		len(outcome.PlannedReviewers) != 1 || len(outcome.PlannedTeams) != 1 || len(outcome.Failures) != 0 {
		t.Fatalf("outcome = %+v", outcome)
	}
	requests := g.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want exactly GET PR + POST request (no waiting/protection calls): %+v", len(requests), requests)
	}
	if requests[0].Method != http.MethodGet || requests[0].Path != "/repos/example/freshayes/pulls/42" {
		t.Fatalf("first request = %+v", requests[0])
	}
	post := requests[1]
	if post.Method != http.MethodPost || post.Path != "/repos/example/freshayes/pulls/42/requested_reviewers" {
		t.Fatalf("second request = %+v", post)
	}
	if post.Auth != "Bearer test-token" {
		t.Fatalf("auth = %q", post.Auth)
	}
	var payload struct {
		Reviewers     []string `json:"reviewers"`
		TeamReviewers []string `json:"team_reviewers"`
	}
	if err := json.Unmarshal(post.Body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reviewers) != 1 || payload.Reviewers[0] != "alice" ||
		len(payload.TeamReviewers) != 1 || payload.TeamReviewers[0] != "team-one" {
		t.Fatalf("payload = %+v", payload)
	}

	// Defaults from options are also accepted, and the alias behaves the same.
	g.clearRequests()
	outcome, err = requester.RequestReviewers(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice"},
		Publish:   true,
	})
	if err != nil || len(outcome.AlreadyRequestedReviewers) != 0 {
		// alice is not part of the fake's existing state, so this request plans it again.
		if err != nil {
			t.Fatalf("RequestReviewers() error: %v", err)
		}
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")); got != 1 {
		t.Fatalf("reviewer POSTs = %d, want 1", got)
	}
}

func TestReviewerRequesterDeduplicatesExistingRequests(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) {
		g.requestedReviewers = []string{"alice", "Bob"}
		g.requestedTeams = []string{"team-one"}
	})
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client:     g.client(t, 0),
		Repository: testRepo,
		PRNumber:   42,
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := requester.Request(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice", "@bob", "@carol", "@example/team-one", "@example/team-two"},
		Publish:   true,
	})
	if err != nil {
		t.Fatalf("Request() error: %v", err)
	}
	if !outcome.Published || len(outcome.RequestedReviewers) != 1 || outcome.RequestedReviewers[0] != "carol" ||
		len(outcome.RequestedTeams) != 1 || outcome.RequestedTeams[0] != "team-two" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(outcome.AlreadyRequestedReviewers) != 2 || len(outcome.AlreadyRequestedTeams) != 1 {
		t.Fatalf("already requested = %+v / %+v", outcome.AlreadyRequestedReviewers, outcome.AlreadyRequestedTeams)
	}
	posts := filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")
	if len(posts) != 1 {
		t.Fatalf("reviewer POSTs = %d, want 1", len(posts))
	}
	var payload struct {
		Reviewers     []string `json:"reviewers"`
		TeamReviewers []string `json:"team_reviewers"`
	}
	if err := json.Unmarshal(posts[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Reviewers) != 1 || payload.Reviewers[0] != "carol" ||
		len(payload.TeamReviewers) != 1 || payload.TeamReviewers[0] != "team-two" {
		t.Fatalf("deduplicated payload = %+v", payload)
	}

	// If every requested reviewer is already present, no POST is sent.
	g.clearRequests()
	outcome, err = requester.Request(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice", "@example/team-one"},
		Publish:   true,
	})
	if err != nil {
		t.Fatalf("existing-only Request() error: %v", err)
	}
	if outcome.Published || len(outcome.RequestedReviewers) != 0 || len(outcome.RequestedTeams) != 0 ||
		len(outcome.AlreadyRequestedReviewers) != 1 || len(outcome.AlreadyRequestedTeams) != 1 {
		t.Fatalf("existing-only outcome = %+v", outcome)
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")); got != 0 {
		t.Fatalf("existing-only reviewer POSTs = %d, want 0", got)
	}
}

func TestReviewerRequesterValidatesSelfOrganizationOrganizationAndHead(t *testing.T) {
	t.Run("PR author self-review becomes partial error while others proceed", func(t *testing.T) {
		g := newFakeGitHub(t)
		g.update(func(g *fakeGitHub) { g.prAuthor = "octocat" })
		requester, err := NewReviewerRequester(ReviewerRequesterOptions{
			Client: g.client(t, 0), Repository: testRepo, PRNumber: 42,
		})
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := requester.Request(context.Background(), ReviewerRequest{
			Reviewers: []string{"@octocat", "@alice"},
			Publish:   true,
		})
		if err == nil || !errors.Is(err, ErrSelfReview) {
			t.Fatalf("error = %v", err)
		}
		var partial *PartialError
		if !errors.As(err, &partial) || partial.Stage != StageHumanReviewers {
			t.Fatalf("partial error = %#v", err)
		}
		if len(outcome.Failures) != 1 || outcome.Failures[0].Target != "@octocat" {
			t.Fatalf("failures = %+v", outcome.Failures)
		}
		if len(outcome.RequestedReviewers) != 1 || outcome.RequestedReviewers[0] != "alice" {
			t.Fatalf("requested = %+v", outcome)
		}
	})

	t.Run("actor self-review is rejected", func(t *testing.T) {
		g := newFakeGitHub(t)
		requester, err := NewReviewerRequester(ReviewerRequesterOptions{
			Client: g.client(t, 0), Repository: testRepo, PRNumber: 42, Actor: "maintainer",
		})
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := requester.Request(context.Background(), ReviewerRequest{
			Reviewers: []string{"@maintainer", "@alice"},
			Publish:   true,
		})
		if err == nil || !errors.Is(err, ErrSelfReview) {
			t.Fatalf("error = %v", err)
		}
		if len(outcome.Failures) != 1 || outcome.Failures[0].Target != "@maintainer" ||
			len(outcome.RequestedReviewers) != 1 || outcome.RequestedReviewers[0] != "alice" {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("team outside repository organization fails before I/O", func(t *testing.T) {
		g := newFakeGitHub(t)
		requester, err := NewReviewerRequester(ReviewerRequesterOptions{
			Client: g.client(t, 0), Repository: testRepo, PRNumber: 42,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = requester.Request(context.Background(), ReviewerRequest{
			Reviewers: []string{"@other/team-one"},
			Publish:   true,
		})
		if err == nil || !errors.Is(err, ErrInvalidOrganization) || !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, review.ErrInvalidRequest) {
			t.Fatalf("error = %v", err)
		}
		if len(g.requestSnapshot()) != 0 {
			t.Fatalf("organization failure made requests: %+v", g.requestSnapshot())
		}
	})

	t.Run("head mismatch fails without requesting", func(t *testing.T) {
		g := newFakeGitHub(t)
		requester, err := NewReviewerRequester(ReviewerRequesterOptions{
			Client: g.client(t, 0), Repository: testRepo, PRNumber: 42,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = requester.Request(context.Background(), ReviewerRequest{
			HeadSHA:   "4444444444444444444444444444444444444444",
			Reviewers: []string{"@alice"},
			Publish:   true,
		})
		if err == nil || !errors.Is(err, ErrHeadMoved) || !errors.Is(err, review.ErrPublish) {
			t.Fatalf("error = %v", err)
		}
		if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")); got != 0 {
			t.Fatalf("reviewer POSTs = %d, want 0", got)
		}
	})
}

func TestReviewerRequesterSyncDoesNotAutoRequest(t *testing.T) {
	g := newFakeGitHub(t)
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client: g.client(t, 0), Repository: testRepo, PRNumber: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if outcome, err := requester.Request(ctx, ReviewerRequest{Trigger: intake.TriggerSynchronize}); err != nil || outcome.Published {
		t.Fatalf("empty sync request = %+v, %v", outcome, err)
	}
	if len(g.requestSnapshot()) != 0 {
		t.Fatalf("empty reviewer list must not call the API: %+v", g.requestSnapshot())
	}
	outcome, err := requester.Request(ctx, ReviewerRequest{
		Reviewers: []string{"@alice"},
		Publish:   true,
		Trigger:   intake.TriggerSynchronize,
	})
	if err == nil || !errors.Is(err, ErrSynchronizeAutoRequest) {
		t.Fatalf("sync request error = %v", err)
	}
	if outcome.Published || len(g.requestSnapshot()) != 0 {
		t.Fatalf("sync request made API calls: outcome=%+v requests=%+v", outcome, g.requestSnapshot())
	}
}

func TestReviewerRequesterPlanWithoutPublishAndValidation(t *testing.T) {
	g := newFakeGitHub(t)
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client: g.client(t, 0), Repository: testRepo, PRNumber: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := requester.Request(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice", "@example/team-one"},
		Publish:   false,
	})
	if err != nil {
		t.Fatalf("plan Request() error: %v", err)
	}
	if outcome.Published || len(outcome.RequestedReviewers) != 0 || len(outcome.RequestedTeams) != 0 ||
		len(outcome.PlannedReviewers) != 1 || outcome.PlannedReviewers[0] != "alice" ||
		len(outcome.PlannedTeams) != 1 || outcome.PlannedTeams[0] != "team-one" {
		t.Fatalf("plan outcome = %+v", outcome)
	}
	if got := len(filterRequests(g.requestSnapshot(), http.MethodPost, "/requested_reviewers")); got != 0 {
		t.Fatalf("plan POSTs = %d, want 0", got)
	}

	for _, tc := range []struct {
		name string
		opts ReviewerRequesterOptions
		req  ReviewerRequest
	}{
		{
			name: "nil client",
			opts: ReviewerRequesterOptions{},
			req:  ReviewerRequest{Repository: testRepo, PRNumber: 42, Reviewers: []string{"@alice"}, Publish: true},
		},
		{
			name: "missing PR",
			opts: ReviewerRequesterOptions{Client: g.client(t, 0), Repository: testRepo},
			req:  ReviewerRequest{Reviewers: []string{"@alice"}, Publish: true},
		},
		{
			name: "invalid repository",
			opts: ReviewerRequesterOptions{Client: g.client(t, 0), Repository: "bad", PRNumber: 42},
			req:  ReviewerRequest{Reviewers: []string{"@alice"}, Publish: true},
		},
		{
			name: "invalid spec",
			opts: ReviewerRequesterOptions{Client: g.client(t, 0), Repository: testRepo, PRNumber: 42},
			req:  ReviewerRequest{Reviewers: []string{"alice"}, Publish: true},
		},
		{
			name: "invalid head sha",
			opts: ReviewerRequesterOptions{Client: g.client(t, 0), Repository: testRepo, PRNumber: 42},
			req:  ReviewerRequest{Reviewers: []string{"@alice"}, HeadSHA: "short", Publish: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := NewReviewerRequester(tc.opts)
			if tc.name == "nil client" {
				if err == nil || !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("NewReviewerRequester(nil client) error = %v", err)
				}
				var nilRequester *ReviewerRequester
				if _, err := nilRequester.Request(context.Background(), tc.req); err == nil || !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("nil requester error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			before := len(g.requestSnapshot())
			if _, err := r.Request(context.Background(), tc.req); err == nil || !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("error = %v", err)
			}
			if len(g.requestSnapshot()) != before {
				t.Fatalf("invalid request made API calls: %+v", g.requestSnapshot()[before:])
			}
		})
	}
}

func TestReviewerRequesterPermissionFailureDetails(t *testing.T) {
	g := newFakeGitHub(t)
	g.update(func(g *fakeGitHub) { g.reviewerRequestState = http.StatusForbidden })
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client: g.client(t, 3), Repository: testRepo, PRNumber: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := requester.Request(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice", "@example/team-one"},
		Publish:   true,
	})
	if err == nil || !errors.Is(err, ErrRequestReviewers) || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("error = %v", err)
	}
	var partial *PartialError
	if !errors.As(err, &partial) || partial.Stage != StageHumanReviewers {
		t.Fatalf("partial error = %#v", err)
	}
	if partial.Stage != StageHumanReviewers || !strings.Contains(partial.Error(), StageHumanReviewers) {
		t.Fatalf("partial error text = %q", partial.Error())
	}
	if outcome.Published || len(outcome.RequestedReviewers) != 0 || len(outcome.RequestedTeams) != 0 ||
		len(outcome.PlannedReviewers) != 1 || len(outcome.PlannedTeams) != 1 {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(outcome.Failures) != 2 {
		t.Fatalf("failures = %+v", outcome.Failures)
	}
	targets := map[string]bool{outcome.Failures[0].Target: true, outcome.Failures[1].Target: true}
	if !targets["@alice"] || !targets["@example/team-one"] {
		t.Fatalf("failure targets = %+v", targets)
	}
	for _, failure := range outcome.Failures {
		if !errors.Is(failure.Err, ErrRequestReviewers) {
			t.Fatalf("failure cause = %v", failure.Err)
		}
	}
	requests := g.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2 (GET + single POST attempt)", len(requests))
	}
	if posts := filterRequests(requests, http.MethodPost, "/requested_reviewers"); len(posts) != 1 {
		t.Fatalf("reviewer POSTs = %d, want 1", len(posts))
	}
}

func TestReviewerRequesterDecodeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42") {
			_, _ = w.Write([]byte(`not-json`))
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	defer server.Close()
	requester, err := NewReviewerRequester(ReviewerRequesterOptions{
		Client: newPublishTestClient(t, server, 0), Repository: testRepo, PRNumber: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := requester.Request(context.Background(), ReviewerRequest{
		Reviewers: []string{"@alice"}, Publish: true,
	}); err == nil || !errors.Is(err, review.ErrPublish) {
		t.Fatalf("decode error = %v", err)
	}
}
