package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func transcriptWithResult(t *testing.T, result string) []byte {
	t.Helper()
	data, err := json.Marshal([]map[string]any{{
		"type":     "result",
		"subtype":  "success",
		"is_error": false,
		"result":   result,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFinalizeRecognizesStructuredEnvelopeVerdictForLocalAndAction(t *testing.T) {
	adapter, err := New(Options{
		SourceEnv:   []string{},
		Credentials: map[string]string{"ANTHROPIC_API_KEY": "secret-token-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	envelope := `{"verdict":"pass","summary":"Structured clean review.","findings":[],"limitations":[]}`
	fenced := "```minao-review\n" + envelope + "\n```"
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"whole json envelope", envelope},
		{"fenced minao-review envelope", fenced},
	} {
		t.Run("local stdout "+tc.name, func(t *testing.T) {
			req := baseRequest()
			req.Instructions += "\n\n## Finding Verification Mode: fast\nReturn the minao-review envelope."
			result, err := adapter.Finalize(context.Background(), FinalizeInput{
				Request: req,
				Stdout:  transcriptWithResult(t, tc.content),
			})
			if err != nil {
				t.Fatalf("Finalize: %v", err)
			}
			if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass {
				t.Fatalf("result = %+v", result)
			}
			if len(result.Limitations) != 0 {
				t.Fatalf("structured verdict emitted limitations: %v", result.Limitations)
			}
		})
		t.Run("action execution file "+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "execution.json")
			if err := os.WriteFile(path, transcriptWithResult(t, tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			req := baseRequest()
			req.Instructions += "\n\n## Finding Verification Mode: fast\nReturn the minao-review envelope."
			result, err := adapter.Finalize(context.Background(), FinalizeInput{
				Request:       req,
				ExecutionFile: path,
			})
			if err != nil {
				t.Fatalf("Finalize: %v", err)
			}
			if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass {
				t.Fatalf("result = %+v", result)
			}
			if len(result.Limitations) != 0 {
				t.Fatalf("structured verdict emitted limitations: %v", result.Limitations)
			}
		})
	}

	// Conflicting embedded markdown still fails closed as a missing verdict.
	conflicting := `{"verdict":"pass","markdown":"Review verdict: REQUEST_CHANGES"}`
	result, err := adapter.Finalize(context.Background(), FinalizeInput{
		Request: baseRequest(),
		Stdout:  transcriptWithResult(t, conflicting),
	})
	if err != nil {
		t.Fatalf("Finalize conflicting: %v", err)
	}
	if result.Verdict != review.VerdictComment || !strings.Contains(strings.Join(result.Limitations, "\n"), "review verdict missing or ambiguous") {
		t.Fatalf("conflicting result = %+v", result)
	}
}

func TestExecuteFakeCLIStructuredEnvelopeApprovesWithVerificationGuidance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake claude wrapper script requires a POSIX shell")
	}
	parent := t.TempDir()
	adapter, err := New(Options{
		Binary:     fakeClaudeBinary(t),
		TempParent: parent,
		SourceEnv:  []string{"PATH=" + os.Getenv("PATH")},
		ExtraEnv: map[string]string{
			"MINAO_CLAUDE_FAKE":   "1",
			"MINAO_CLAUDE_MODE":   "success",
			"MINAO_CLAUDE_RESULT": `{"verdict":"pass","summary":"Structured clean review."}`,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	req := baseRequest()
	req.Instructions += "\n\n## Finding Verification Mode: fast\nReturn the minao-review envelope."
	result, err := adapter.Execute(context.Background(), req, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Status != review.StatusCompleted || result.Verdict != review.VerdictPass {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("structured envelope execution emitted limitations: %v", result.Limitations)
	}
	if !strings.Contains(result.Markdown, `"verdict":"pass"`) {
		t.Fatalf("structured markdown was not preserved: %q", result.Markdown)
	}
	assertDirEmpty(t, parent)
}
