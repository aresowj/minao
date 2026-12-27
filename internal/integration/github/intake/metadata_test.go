package intake

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const testSHA = "3333333333333333333333333333333333333333"

func newTestClient(t *testing.T, server *httptest.Server, maxAttempts int) *Client {
	t.Helper()
	client, err := NewClient(ClientOptions{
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

func TestClientRetriesReplayBodyAndReturnsLastFailure(t *testing.T) {
	var attempts int32
	var bodyMu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q, want bearer token", got)
		}
		if r.Method != http.MethodPost || r.URL.Path != "/repos/example/minao/issues/42/comments" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		bodyMu.Lock()
		bodies = append(bodies, string(body))
		bodyMu.Unlock()
		if n < 3 {
			http.Error(w, `{"message":"transient"}`, http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":9001}`))
	}))
	defer server.Close()
	client := newTestClient(t, server, 0)
	payload := []byte(`{"body":"hello"}`)
	resp, err := client.Do(context.Background(), Request{
		Method: http.MethodPost,
		Path:   "repos/example/minao/issues/42/comments",
		Body:   payload,
	})
	if err != nil {
		t.Fatalf("Do() error: %v", err)
	}
	if resp.StatusCode != http.StatusOK || string(resp.Body) != `{"id":9001}` {
		t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
	bodyMu.Lock()
	copiedBodies := append([]string(nil), bodies...)
	bodyMu.Unlock()
	for i, body := range copiedBodies {
		if body != string(payload) {
			t.Fatalf("attempt %d body = %q, want replayed %q", i+1, body, payload)
		}
	}

	// A persistent failure stops after the bounded retry count and never leaks
	// credentials from a response body.
	var failingAttempts int32
	failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&failingAttempts, 1)
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"failed with test-token"}`))
	}))
	defer failingServer.Close()
	failing := newTestClient(t, failingServer, 0)
	_, err = failing.Do(context.Background(), Request{
		Method: http.MethodPost,
		Path:   "repos/example/minao/issues/42/comments",
		Body:   payload,
	})
	if err == nil {
		t.Fatal("persistent failure must error")
	}
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *HTTPError", err, err)
	}
	if httpErr.StatusCode != http.StatusInternalServerError || httpErr.Attempts != 3 {
		t.Fatalf("HTTPError = %+v", httpErr)
	}
	if strings.Contains(err.Error(), "test-token") {
		t.Fatalf("error leaked token: %v", err)
	}
	if got := atomic.LoadInt32(&failingAttempts); got != 3 {
		t.Fatalf("persistent attempts = %d, want 3", got)
	}

	// An explicit MaxAttempts=1 disables replay for ambiguous writes.
	atomic.StoreInt32(&failingAttempts, 0)
	_, err = failing.Do(context.Background(), Request{
		Method:      http.MethodPost,
		Path:        "repos/example/minao/issues/42/comments",
		Body:        payload,
		MaxAttempts: 1,
	})
	if err == nil || atomic.LoadInt32(&failingAttempts) != 1 {
		t.Fatalf("MaxAttempts=1 error=%v attempts=%d", err, atomic.LoadInt32(&failingAttempts))
	}
}

func TestClientCancellationStopsRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var attempts int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		cancel()
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer server.Close()
	client := newTestClient(t, server, 0)
	_, err := client.Get(ctx, "repos/example/minao/pulls/42")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
}

func TestClientPaginationAndOriginGuard(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/example/minao/issues/42/comments" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("per_page") != "100" {
			t.Errorf("per_page = %q, want 100", r.URL.Query().Get("per_page"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", `<`+server.URL+`/repos/example/minao/issues/42/comments?per_page=100&page=2>; rel="next", <`+server.URL+`/repos/example/minao/issues/42/comments?per_page=100&page=2>; rel="last"`)
			_, _ = w.Write([]byte(`[{"id":1},{"id":2}]`))
		case "2":
			_, _ = w.Write([]byte(`[{"id":3},{"id":4}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, 0)
	items, err := client.GetPaginated(context.Background(), "repos/example/minao/issues/42/comments")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 4 {
		t.Fatalf("items = %d, want 4", len(items))
	}
	for i, want := range []int{1, 2, 3, 4} {
		var got struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(items[i], &got); err != nil {
			t.Fatal(err)
		}
		if got.ID != want {
			t.Fatalf("item[%d] = %d, want %d", i, got.ID, want)
		}
	}

	// A next link pointing at another origin must fail without sending the token.
	var otherHits int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&otherHits, 1)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer other.Close()
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<`+other.URL+`/steal>; rel="next"`)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer evil.Close()
	evilClient := newTestClient(t, evil, 1)
	if err := evilClient.GetPages(context.Background(), "repos/example/minao/issues/42/comments", func(Response) error { return nil }); err == nil {
		t.Fatal("cross-origin pagination link must fail")
	}
	if got := atomic.LoadInt32(&otherHits); got != 0 {
		t.Fatalf("cross-origin server received %d requests", got)
	}
}

func TestFetchPullRequestMetadataAndResolveHead(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/repos/example/minao/pulls/42" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"number": 42,
			"title": "Synthetic PR",
			"user": {"login": "octocat"},
			"html_url": "https://github.com/example/minao/pull/42",
			"draft": false,
			"head": {"sha": "3333333333333333333333333333333333333333", "ref": "feat/x", "repo": {"full_name": "example/minao"}},
			"base": {"sha": "1111111111111111111111111111111111111111", "ref": "main", "repo": {"full_name": "example/minao"}}
		}`))
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)

	pr, err := FetchPullRequest(context.Background(), client, "example/minao", 42)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Repository != "example/minao" || pr.Number != 42 || pr.Title != "Synthetic PR" || pr.Author != "octocat" ||
		pr.URL != "https://github.com/example/minao/pull/42" || pr.HeadRef != "feat/x" ||
		pr.HeadSHA != testSHA || pr.HeadRepository != "example/minao" ||
		pr.BaseRef != "main" || pr.BaseSHA != "1111111111111111111111111111111111111111" ||
		pr.BaseRepository != "example/minao" || pr.Fork || !pr.TrustedHead() {
		t.Fatalf("unexpected metadata: %+v", pr)
	}
	if err := pr.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}

	// Event data resolves without touching the API when the exact SHA is present.
	atomic.StoreInt32(&calls, 0)
	head, err := ResolveHead(context.Background(), client, "example/minao", Event{
		Name: EventPullRequest, PRNumber: 42, HeadSHA: testSHA, HeadRepository: "example/minao",
	})
	if err != nil {
		t.Fatal(err)
	}
	if head.SHA != testSHA || !head.Trusted || head.Fork || head.CheckoutRef != testSHA || head.Source != "event" {
		t.Fatalf("same-repo event head = %+v", head)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("event head resolution made %d API calls", got)
	}

	// Event data from a fork is untrusted and never exposes a checkout ref.
	head, err = ResolveHead(context.Background(), client, "example/minao", Event{
		Name: EventPullRequest, PRNumber: 42, HeadSHA: testSHA, HeadRepository: "fork/example",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !head.Fork || head.Trusted || head.CheckoutRef != "" || head.Repository != "fork/example" {
		t.Fatalf("fork event head = %+v", head)
	}

	// Missing event head resolves through the API; API failure fails closed
	// rather than substituting the base/default commit.
	head, err = ResolveHead(context.Background(), client, "example/minao", Event{
		Name: EventIssueComment, IssueNumber: 42, IssueIsPullRequest: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if head.SHA != testSHA || !head.Trusted || head.Source != "api" || head.CheckoutRef != testSHA {
		t.Fatalf("API-resolved head = %+v", head)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("API head resolution calls = %d, want 1", got)
	}
	// Validation failures never return a fallback commit.
	if _, err := ResolveHead(context.Background(), client, "example/minao", Event{
		Name: EventPullRequest, PRNumber: 42, HeadSHA: "not-a-sha", HeadRepository: "example/minao",
	}); !errors.Is(err, ErrUnresolvedHead) {
		t.Fatalf("invalid head error = %v", err)
	}
	if _, err := ResolveHead(context.Background(), client, "example/minao", Event{Name: EventWorkflowDispatch}); !errors.Is(err, ErrUnresolvedHead) {
		t.Fatalf("missing PR number error = %v", err)
	}

	// Server-side fork metadata, invalid head metadata, and missing repository.
	forkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":42,"isCrossRepository":true,"head":{"sha":"3333333333333333333333333333333333333333","ref":"feat/fork","repo":{"full_name":"fork-owner/minao"}},"base":{"sha":"1111111111111111111111111111111111111111","ref":"main","repo":{"full_name":"example/minao"}}}`))
	}))
	defer forkServer.Close()
	forkClient := newTestClient(t, forkServer, 1)
	forkPR, err := FetchPullRequest(context.Background(), forkClient, "example/minao", 42)
	if err != nil {
		t.Fatal(err)
	}
	if !forkPR.Fork || forkPR.TrustedHead() || forkPR.HeadRepository != "fork-owner/minao" {
		t.Fatalf("fork metadata = %+v", forkPR)
	}
	invalidServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"number":42,"head":{"sha":"abc","repo":{"full_name":"example/minao"}},"base":{"sha":"1111111111111111111111111111111111111111"}}`))
	}))
	defer invalidServer.Close()
	invalidClient := newTestClient(t, invalidServer, 1)
	if _, err := FetchPullRequest(context.Background(), invalidClient, "example/minao", 42); !errors.Is(err, ErrUnresolvedHead) {
		t.Fatalf("invalid metadata error = %v", err)
	}
	missingRepoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"number":42,"head":{"sha":"3333333333333333333333333333333333333333","repo":null},"base":{"sha":"1111111111111111111111111111111111111111","repo":{"full_name":"example/minao"}}}`))
	}))
	defer missingRepoServer.Close()
	missingRepoClient := newTestClient(t, missingRepoServer, 1)
	missingRepoPR, err := FetchPullRequest(context.Background(), missingRepoClient, "example/minao", 42)
	if err != nil {
		t.Fatal(err)
	}
	if missingRepoPR.TrustedHead() {
		t.Fatalf("metadata without head repository must be untrusted: %+v", missingRepoPR)
	}

	// API failure fails closed on head resolution.
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusBadGateway)
	}))
	defer failServer.Close()
	failClient := newTestClient(t, failServer, 1)
	if _, err := ResolveHead(context.Background(), failClient, "example/minao", Event{
		Name: EventIssueComment, IssueNumber: 42, IssueIsPullRequest: true,
	}); !errors.Is(err, ErrUnresolvedHead) {
		t.Fatalf("API error = %v, want ErrUnresolvedHead", err)
	}
}

func TestLastReviewedSHATrustedBotStamp(t *testing.T) {
	const c2 = "2222222222222222222222222222222222222222"
	c4 := strings.Repeat("4", 64)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/example/minao/issues/42/comments" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "", "1":
			w.Header().Set("Link", `<`+server.URL+`/repos/example/minao/issues/42/comments?per_page=100&page=2>; rel="next"`)
			_, _ = w.Write([]byte(`[
				{"id":5,"user":{"login":"github-actions[bot]"},"body":"AI PR review\n\n<!-- ai-review-sha: ` + c2 + ` -->"},
				{"id":6,"user":{"login":"mallory"},"body":"<!-- ai-review-sha: ` + testSHA + ` -->"}
			]`))
		case "2":
			// Duplicate delivery of the earlier bot comment plus the newest stamp.
			_, _ = w.Write([]byte(`[
				{"id":5,"user":{"login":"github-actions[bot]"},"body":"<!-- ai-review-sha: ` + c2 + ` -->"},
				{"id":8,"user":{"login":"github-actions[bot]"},"body":"AI PR review\n\n<!-- ai-review-sha: ` + c4 + ` -->\n<!-- ai-review-sha: ` + c4 + ` -->"},
				{"id":9,"user":{"login":"github-actions[bot]"},"body":"AI PR review with no stamp"},
				{"id":10,"user":{"login":"mallory"},"body":"<!-- ai-review-sha: ` + testSHA + ` -->"}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)
	sha, err := LastReviewedSHA(context.Background(), client, "example/minao", 42)
	if err != nil {
		t.Fatal(err)
	}
	if sha != c4 {
		t.Fatalf("LastReviewedSHA() = %q, want %q", sha, c4)
	}

	noStamp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"github-actions[bot]"},"body":"no marker"},{"user":{"login":"mallory"},"body":"<!-- ai-review-sha: 2222222222222222222222222222222222222222 -->"}]`))
	}))
	defer noStamp.Close()
	if sha, err := LastReviewedSHA(context.Background(), newTestClient(t, noStamp, 1), "example/minao", 42); err != nil || sha != "" {
		t.Fatalf("no-stamp result = %q, %v", sha, err)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer fail.Close()
	if _, err := LastReviewedSHA(context.Background(), newTestClient(t, fail, 1), "example/minao", 42); err == nil {
		t.Fatal("API failure must return an error")
	}
}

func TestPriorAIReviewBodyMatchesCommitAndTruncatesSafely(t *testing.T) {
	// Each case places the raw byte cut inside a multibyte rune so the
	// rune-boundary adjustment is exercised.
	cases := []struct {
		name   string
		prefix string
		filler string
	}{
		{"2-byte rune", "HEADER", "é"},
		{"3-byte rune", "H", "€"},
		{"4-byte rune", "H", "😀"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			huge := tc.prefix + strings.Repeat(tc.filler, MaxPriorReviewBodyBytes)
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/example/minao/pulls/42/reviews" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Query().Get("page") {
				case "", "1":
					w.Header().Set("Link", `<`+server.URL+`/repos/example/minao/pulls/42/reviews?per_page=100&page=2>; rel="next"`)
					_, _ = w.Write([]byte(`[
						{"id":1,"user":{"login":"github-actions[bot]"},"state":"COMMENTED","commit_id":"` + testSHA + `","body":"first body"},
						{"id":2,"user":{"login":"human"},"state":"COMMENTED","commit_id":"` + testSHA + `","body":"human body must be ignored"}
					]`))
				case "2":
					payload, _ := json.Marshal([]map[string]any{
						{"id": 3, "user": map[string]string{"login": "github-actions[bot]"}, "state": "COMMENTED", "commit_id": testSHA, "body": ""},
						{"id": 4, "user": map[string]string{"login": "github-actions[bot]"}, "state": "COMMENTED", "commit_id": strings.Repeat("4", 40), "body": "other commit must be ignored"},
						{"id": 5, "user": map[string]string{"login": "github-actions[bot]"}, "state": "COMMENTED", "commit_id": testSHA, "body": huge},
					})
					_, _ = w.Write(payload)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := newTestClient(t, server, 1)
			body, truncated, err := PriorAIReviewBody(context.Background(), client, "example/minao", 42, testSHA)
			if err != nil {
				t.Fatal(err)
			}
			if !truncated {
				t.Fatal("PriorAIReviewBody() truncated = false, want true")
			}
			if len(body) > MaxPriorReviewBodyBytes {
				t.Fatalf("PriorAIReviewBody().len = %d, want <= %d", len(body), MaxPriorReviewBodyBytes)
			}
			if !strings.HasPrefix(body, tc.prefix) {
				t.Fatalf("PriorAIReviewBody() lost the latest trusted review body")
			}
			noticeStart := strings.Index(body, "\n\n[Previous review truncated")
			if noticeStart <= 0 {
				t.Fatalf("PriorAIReviewBody() missing truncation notice: %q", body[len(body)-120:])
			}
			originalCut := MaxPriorReviewBodyBytes - (len(body) - noticeStart)
			if originalCut <= 0 || originalCut >= len(huge) || utf8.RuneStart(huge[originalCut]) {
				t.Fatalf("test case does not place cut inside a rune at byte %d", originalCut)
			}
			if strings.Contains(body, "other commit must be ignored") {
				t.Fatal("PriorAIReviewBody() used a review for a different commit")
			}
			if !utf8.ValidString(body) {
				t.Fatal("PriorAIReviewBody() split a UTF-8 character")
			}
		})
	}

	mismatch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"github-actions[bot]"},"commit_id":"` + strings.Repeat("4", 40) + `","body":"stale review"}]`))
	}))
	defer mismatch.Close()
	if body, truncated, err := PriorAIReviewBody(context.Background(), newTestClient(t, mismatch, 1), "example/minao", 42, testSHA); err != nil || body != "" || truncated {
		t.Fatalf("mismatched commit body = %q, %v, %v", body, truncated, err)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"user":{"login":"github-actions[bot]"},"commit_id":"` + testSHA + `","body":""},{"user":{"login":"human"},"commit_id":"` + testSHA + `","body":"ignored"}]`))
	}))
	defer empty.Close()
	if body, truncated, err := PriorAIReviewBody(context.Background(), newTestClient(t, empty, 1), "example/minao", 42, testSHA); err != nil || body != "" || truncated {
		t.Fatalf("empty prior body = %q, %v, %v", body, truncated, err)
	}

	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	defer fail.Close()
	if _, _, err := PriorAIReviewBody(context.Background(), newTestClient(t, fail, 1), "example/minao", 42, testSHA); err == nil {
		t.Fatal("API failure must return an error")
	}
}

func TestReviewStampFormat(t *testing.T) {
	if got := FormatReviewStamp(testSHA); got != "<!-- ai-review-sha: "+testSHA+" -->" {
		t.Fatalf("FormatReviewStamp() = %q", got)
	}
	appended := AppendReviewStamp("status", testSHA)
	if appended != "status\n<!-- ai-review-sha: "+testSHA+" -->\n" {
		t.Fatalf("AppendReviewStamp() = %q", appended)
	}
	if !reviewStampPattern.MatchString(appended) {
		t.Fatal("formatted stamp must parse with the trusted marker pattern")
	}
}

func TestCommitSHAAndReviewStampValidation(t *testing.T) {
	for _, n := range []int{39, 40, 41, 63, 64, 65} {
		sha := strings.Repeat("a", n)
		want := n == 40 || n == 64
		if ValidCommitSHA(sha) != want || reviewStampPattern.MatchString(FormatReviewStamp(sha)) != want {
			t.Errorf("unexpected validation for %d hex characters", n)
		}
	}
	for _, sha := range []string{strings.Repeat("A", 64), strings.Repeat("g", 64), testSHA + "\n"} {
		if ValidCommitSHA(sha) || reviewStampPattern.MatchString(FormatReviewStamp(sha)) {
			t.Errorf("accepted malformed commit ID %q", sha)
		}
	}
}
