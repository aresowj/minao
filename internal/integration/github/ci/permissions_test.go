package ci

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/backend/claude"
)

func TestCIActionPrepareThreadsTrustedShellPermissionsLocal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		config   string
		wantMode string
		wantCmd  []string
		wantArg  string
		denyArg  string
	}{
		{
			name:     "allowlist",
			config:   `{"version":2,"permissions":{"shell":"allowlist","allowedCommands":["go test *"]}}`,
			wantMode: "allowlist",
			wantCmd:  []string{"go test *"},
			wantArg:  "'Bash(go test:*)'",
			denyArg:  "'ScheduleWakeup'",
		},
		{
			name:     "full",
			config:   `{"version":2,"permissions":{"shell":"full"}}`,
			wantMode: "full",
			wantArg:  "'Bash'",
			denyArg:  "'ScheduleWakeup'",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCIHarness(t, false)
			writeCIFile(t, filepath.Join(h.policyRoot, ".minao", "config.json"), tc.config)
			var plannerInput ActionPlanInput
			h.runner.opts.ActionPlanner = func(in ActionPlanInput) (ActionPlan, error) {
				plannerInput = in
				built, err := claude.BuildClaudePromptAndArgs(claude.PrepareInput{
					PRNumber:             in.PRNumber,
					AutoFix:              in.AutoFix,
					ReviewMode:           in.ReviewMode,
					LastReviewedSHA:      in.LastReviewedSHA,
					ReviewHead:           in.ReviewHead,
					ReviewBase:           in.ReviewBase,
					Model:                in.Model,
					Effort:               in.Effort,
					GitHubRepository:     in.GitHubRepository,
					GitHubWorkspace:      in.GitHubWorkspace,
					Home:                 in.Home,
					ShellMode:            in.ShellMode,
					AllowedShellCommands: in.AllowedShellCommands,
				})
				return ActionPlan{Prompt: built.ClaudePrompt, Args: built.ClaudeArgs}, err
			}
			prepared, err := h.prepare("workflow_dispatch", h.dispatchEvent(map[string]any{"provider": "anthropic"}))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if plannerInput.ShellMode != tc.wantMode {
				t.Fatalf("planner shell mode = %q, want %q", plannerInput.ShellMode, tc.wantMode)
			}
			if len(plannerInput.AllowedShellCommands) != len(tc.wantCmd) {
				t.Fatalf("planner allowed commands = %v, want %v", plannerInput.AllowedShellCommands, tc.wantCmd)
			}
			for i, want := range tc.wantCmd {
				if plannerInput.AllowedShellCommands[i] != want {
					t.Fatalf("planner allowed command[%d] = %q, want %q", i, plannerInput.AllowedShellCommands[i], want)
				}
			}
			if !strings.Contains(prepared.ClaudeArgs, tc.wantArg) || !strings.Contains(prepared.ClaudeArgs, tc.denyArg) {
				t.Fatalf("claude args = %q, want %q and %q", prepared.ClaudeArgs, tc.wantArg, tc.denyArg)
			}
			if tc.wantMode == "allowlist" {
				if !strings.Contains(prepared.ClaudeArgs, "'Bash(git *--no-index*)'") {
					t.Fatalf("allowlist claude args missing dangerous git flag deny: %q", prepared.ClaudeArgs)
				}
				if strings.Contains(prepared.ClaudeArgs, "'Bash(git diff:*)'") {
					t.Fatalf("allowlist claude args must not grant broad git diff: %q", prepared.ClaudeArgs)
				}
			}
		})
	}
}
