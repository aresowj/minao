package ci

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/freshayes/internal/backend/claude"
	composer "github.com/aresowj/freshayes/internal/prompt"
	"github.com/aresowj/freshayes/internal/review"
)

func TestCITrustedInstructions(t *testing.T) {
	for _, provider := range []string{"deepseek", "anthropic"} {
		t.Run(provider, func(t *testing.T) {
			h := newCIHarness(t, false)
			h.runner.opts.ActionPlanner = func(in ActionPlanInput) (ActionPlan, error) {
				built, err := claude.BuildClaudePromptAndArgs(claude.PrepareInput{
					ProjectInstructions: in.ProjectInstructions,
					PRNumber:            in.PRNumber,
					Model:               in.Model,
					Effort:              in.Effort,
					GitHubRepository:    in.GitHubRepository,
				})
				return ActionPlan{Prompt: built.ClaudePrompt, Args: built.ClaudeArgs}, err
			}
			writeCIFile(t, filepath.Join(h.policyRoot, ".freshayes", "instructions.md"), "Trusted policy canary")
			writeCIFile(t, filepath.Join(h.repo.dir, ".freshayes", "instructions.md"), "Workspace canary")
			prepared, err := h.prepare("workflow_dispatch", h.dispatchEvent(map[string]any{"provider": provider}))
			if err != nil {
				t.Fatal(err)
			}
			prompt := prepared.ClaudePrompt
			if provider == "deepseek" {
				state, err := LoadState(StateFilePath(h.stateDir))
				if err != nil {
					t.Fatal(err)
				}
				var captured review.ExecutionRequest
				h.backend.execute = func(_ context.Context, req review.ExecutionRequest, _ review.Observer) (review.ExecutionResult, error) {
					captured = req
					return review.ExecutionResult{Status: review.StatusCompleted, Verdict: review.VerdictComment, Markdown: "Looks fine.\n\nReview verdict: COMMENT\n"}, nil
				}
				if _, err := h.runner.Execute(context.Background(), h.runRequest()); err != nil {
					t.Fatal(err)
				}
				composed, err := composer.Compose(composer.Input{Request: state.Request, Context: captured.Context})
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(composed, "Synthetic PR") != 1 {
					t.Fatal("expected exactly one PR title in composed prompt")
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
			} else if strings.Index(prompt, "End with exactly one standalone line") <= strings.Index(prompt, "Trusted policy canary") {
				t.Fatal("Claude verdict contract must follow project instructions")
			} else if prepared.PromptSHA256 != sha256Hex(prompt) || prepared.PromptBytes != len(prompt) {
				t.Fatal("action prompt metadata does not include policy")
			}
			if !strings.Contains(prompt, "Trusted policy canary") || strings.Contains(prompt, "Workspace canary") || strings.Contains(prompt, "Synthetic PR") {
				t.Fatalf("unexpected trusted instructions: %q", prompt)
			}
		})
	}
}
