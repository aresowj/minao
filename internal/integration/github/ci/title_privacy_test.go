package ci

import (
	"context"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestCITitleRedactionLimitationSurvivesPrepareExecute(t *testing.T) {
	const secret = "synthetic-ci-title-secret-951"
	h := newCIHarness(t, false)
	h.hub.setTitle("Fix API_KEY=" + secret)
	eventPath := h.dispatchEvent(map[string]any{"provider": "deepseek"})
	if _, err := h.prepare("workflow_dispatch", eventPath); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	state, err := LoadState(StateFilePath(h.stateDir))
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if !state.TitleRedacted {
		t.Fatal("prepared state did not persist title redaction flag")
	}
	if strings.Contains(state.Title, secret) {
		t.Fatalf("prepared state title leaked secret: %q", state.Title)
	}
	h.backend.execute = func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
		return review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks clean.",
		}, nil
	}
	result, err := h.runner.Execute(context.Background(), h.runRequest())
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != string(review.StatusCompleted) || result.Verdict != string(review.VerdictComment) ||
		result.RequestedEvent != "COMMENT" {
		t.Fatalf("title limitation must withhold structured approval: %+v", result)
	}
	h.backend.mu.Lock()
	contexts := append([]review.ReviewContext(nil), h.backend.contexts...)
	h.backend.mu.Unlock()
	if len(contexts) == 0 {
		t.Fatal("backend did not receive a review context")
	}
	for _, ctx := range contexts {
		for _, block := range ctx.Text {
			if strings.Contains(block.Text, secret) {
				t.Fatalf("block %q leaked secret: %q", block.Label, block.Text)
			}
		}
		joined := strings.Join(ctx.Limitations, "\n")
		if strings.Contains(joined, secret) || !strings.Contains(joined, "redacted sensitive content in pull request title") {
			t.Fatalf("limitations = %q", joined)
		}
	}
}
