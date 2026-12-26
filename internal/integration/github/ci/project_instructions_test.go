package ci

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/review"
)

func TestCITrustedInstructions(t *testing.T) {
	for _, provider := range []string{"deepseek", "anthropic"} {
		t.Run(provider, func(t *testing.T) {
			h := newCIHarness(t, false)
			writeCIFile(t, filepath.Join(h.policyRoot, ".freshayes", "instructions.md"), "Trusted policy canary")
			writeCIFile(t, filepath.Join(h.repo.dir, ".freshayes", "instructions.md"), "Workspace canary")
			prepared, err := h.prepare("workflow_dispatch", h.dispatchEvent(map[string]any{"provider": provider}))
			if err != nil {
				t.Fatal(err)
			}
			prompt := prepared.ClaudePrompt
			if provider == "deepseek" {
				var captured review.ExecutionRequest
				h.backend.execute = func(_ context.Context, req review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					captured = req
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Looks fine.\n\nReview verdict: COMMENT\n"}, nil
				}
				if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
					t.Fatal(err)
				}
				prompt = captured.Instructions
				found := false
				for _, block := range captured.Context.Text {
					if block.Label == "pr:title" && block.Text == "Synthetic PR" {
						found = true
					}
				}
				if !found {
					t.Fatal("missing PR title in untrusted context")
				}
			} else if prepared.PromptSHA256 != sha256Hex(prompt) || prepared.PromptBytes != len(prompt) {
				t.Fatal("action prompt metadata does not include policy")
			}
			if !strings.Contains(prompt, "Trusted policy canary") || strings.Contains(prompt, "Workspace canary") || strings.Contains(prompt, "Synthetic PR") {
				t.Fatalf("unexpected trusted instructions: %q", prompt)
			}
		})
	}
}
