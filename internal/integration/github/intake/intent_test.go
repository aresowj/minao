package intake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestFetchPRIntentBoundsAndOnlyFetchesSameRepositoryLinkedIssues(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/example/review/issues/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "Issue title",
				"body":     "Issue body",
				"html_url": "https://github.com/example/review/issues/7",
			})
		case "/repos/example/review/issues/8":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   8,
				"title":    "Second issue",
				"body":     strings.Repeat("x", 100),
				"html_url": "https://github.com/example/review/issues/8",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)
	pr := PullRequest{
		Repository: "example/review",
		Number:     42,
		Title:      "PR title",
		Body:       "Implements requirement. Fixes #7, fixes example/other#9, and resolves #8. Also https://github.com/example/other/issues/10 and https://github.com/example/review/issues/7.",
		HeadSHA:    testSHA,
	}
	intent, err := FetchPRIntent(context.Background(), client, "example/review", pr)
	if err != nil {
		t.Fatalf("FetchPRIntent: %v", err)
	}
	if intent.Title != "PR title" || !strings.Contains(intent.Body, "Fixes #7") {
		t.Fatalf("intent = %+v", intent)
	}
	if len(intent.Linked) != 2 || intent.Linked[0].Number != 7 || intent.Linked[1].Number != 8 {
		t.Fatalf("linked = %+v", intent.Linked)
	}
	if intent.Linked[0].Title != "Issue title" || intent.Linked[0].Body != "Issue body" {
		t.Fatalf("linked issue content = %+v", intent.Linked[0])
	}
	notes := strings.Join(intent.Notes, "\n")
	if !strings.Contains(notes, "example/other#9") || !strings.Contains(notes, "example/other#10") {
		t.Fatalf("outside-repository notes = %q", notes)
	}
	if lims := strings.Join(intent.LimitationsList(), "\n"); !strings.Contains(lims, "outside the reviewed repository") {
		t.Fatalf("outside-repository notes not promoted to limitations: %q", lims)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	for _, request := range gotRequests {
		if strings.Contains(request, "other") || strings.Contains(request, "/9") || strings.Contains(request, "/10") {
			t.Fatalf("outside-repository issue was fetched: %v", gotRequests)
		}
	}
	if len(gotRequests) != 2 {
		t.Fatalf("requests = %v, want only issues 7 and 8", gotRequests)
	}

	// Bound body truncation and large linked issue bodies explicitly.
	longBody := strings.Repeat("a", 20_000)
	pr.Body = longBody + "\nFixes #7"
	prLinked := PullRequest{Repository: "example/review", Number: 42, Title: strings.Repeat("t", 1000), Body: pr.Body, HeadSHA: testSHA}
	result, err := FetchPRIntent(context.Background(), client, "example/review", prLinked)
	if err != nil {
		t.Fatalf("FetchPRIntent truncated: %v", err)
	}
	if !result.BodyTruncated || len(result.Body) > 16*1024 || len(result.Title) > 512 {
		t.Fatalf("truncation bounds not applied: title=%d body=%d truncated=%v", len(result.Title), len(result.Body), result.BodyTruncated)
	}
	if len(result.LimitationsList()) == 0 {
		t.Fatal("expected truncation limitation")
	}
}

func TestFetchPRIntentPromotesLinkedRequirementGapsToLimitations(t *testing.T) {
	pr := PullRequest{
		Repository: "example/review",
		Number:     42,
		Title:      "PR title",
		Body:       "Fixes #1, fixes #2, fixes #3, fixes #4, fixes #5, fixes #6",
		HeadSHA:    testSHA,
	}
	intent, err := FetchPRIntent(context.Background(), nil, "example/review", pr)
	if err != nil {
		t.Fatalf("FetchPRIntent nil client: %v", err)
	}
	lims := strings.Join(intent.LimitationsList(), "\n")
	if !strings.Contains(lims, "Only the first 5 of 6 linked requirement references") {
		t.Fatalf("truncation note not promoted to limitations: %q", lims)
	}
	if !strings.Contains(lims, "GitHub client is unavailable") {
		t.Fatalf("unavailable client note not promoted to limitations: %q", lims)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	defer server.Close()
	client := newTestClient(t, server, 1)
	pr.Body = "Fixes #404"
	intent, err = FetchPRIntent(context.Background(), client, "example/review", pr)
	if err != nil {
		t.Fatalf("FetchPRIntent missing issue: %v", err)
	}
	lims = strings.Join(intent.LimitationsList(), "\n")
	if !strings.Contains(lims, "Linked requirement #404 was not available from GitHub") {
		t.Fatalf("fetch failure note not promoted to limitations: %q", lims)
	}
}
