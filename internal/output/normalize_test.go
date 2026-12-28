package output

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestNormalizeExecutionResultStructuredOnlyDoesNotReparseMarkdown(t *testing.T) {
	result, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictPass,
		Summary:        "The change is safe.",
		// Conflicting presentation Markdown must not overwrite the authoritative verdict.
		Markdown: "Review verdict: REQUEST_CHANGES\n",
	}, ParseOptions{})
	if err != nil {
		t.Fatalf("NormalizeExecutionResult: %v", err)
	}
	if result.Verdict != review.VerdictPass {
		t.Fatalf("verdict = %q, want pass", result.Verdict)
	}
	if result.Summary != "The change is safe." {
		t.Fatalf("summary = %q", result.Summary)
	}
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Fatalf("markdown was not regenerated canonically: %q", result.Markdown)
	}
	if !strings.Contains(result.Markdown, "Review verdict: APPROVE") || strings.Contains(result.Markdown, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("markdown has inconsistent verdict: %q", result.Markdown)
	}
	if len(result.Limitations) != 0 {
		t.Fatalf("unexpected limitations: %v", result.Limitations)
	}

	finding := validFinding()
	finding.Severity = review.Severity(" HIGH ")
	structuredOnly, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictChangesRequested,
		Findings:       []review.Finding{finding},
	}, ParseOptions{})
	if err != nil {
		t.Fatalf("structured-only NormalizeExecutionResult: %v", err)
	}
	if !strings.Contains(structuredOnly.Markdown, "internal/widget/widget.go:10-12") ||
		!strings.Contains(structuredOnly.Markdown, "Review verdict: REQUEST_CHANGES") {
		t.Fatalf("markdown = %q, want canonical structured markdown", structuredOnly.Markdown)
	}
	if len(structuredOnly.Findings) != 1 || structuredOnly.Findings[0].Severity != review.SeverityHigh {
		t.Fatalf("findings = %+v", structuredOnly.Findings)
	}
	if finding.Severity != review.Severity(" HIGH ") {
		t.Fatalf("input finding was mutated: %q", finding.Severity)
	}
}

func TestNormalizeExecutionResultLimitationsWithholdApproval(t *testing.T) {
	t.Run("limitations", func(t *testing.T) {
		result, err := NormalizeExecutionResult(review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks clean.",
			Limitations:    []string{"binary asset skipped"},
		}, ParseOptions{})
		if err != nil {
			t.Fatalf("NormalizeExecutionResult: %v", err)
		}
		if result.Verdict != review.VerdictComment {
			t.Fatalf("verdict = %q, want comment", result.Verdict)
		}
		if !containsString(result.Limitations, "binary asset skipped") || !containsString(result.Limitations, downgradeWarning) {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})

	t.Run("findings", func(t *testing.T) {
		result, err := NormalizeExecutionResult(review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "One finding.",
			Findings:       []review.Finding{validFinding()},
		}, ParseOptions{})
		if err != nil {
			t.Fatalf("NormalizeExecutionResult: %v", err)
		}
		if result.Verdict != review.VerdictComment {
			t.Fatalf("verdict = %q, want comment", result.Verdict)
		}
		if !containsString(result.Limitations, downgradeWarning) {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})
}

func TestNormalizeExecutionResultRawEmptyRejected(t *testing.T) {
	for _, markdown := range []string{"", " \n\t "} {
		result, err := NormalizeExecutionResult(review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictPass,
			Summary:  "fields alone are not a raw response",
			Markdown: markdown,
		}, ParseOptions{})
		if err == nil {
			t.Fatalf("NormalizeExecutionResult(%q) succeeded with %+v", markdown, result)
		}
		if review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("NormalizeExecutionResult(%q) class = %q, want incomplete", markdown, review.ErrorClassOf(err))
		}
	}
}

func TestNormalizeExecutionResultStructuredRejectsMalformed(t *testing.T) {
	findingWithPath := validFinding()
	findingWithPath.Location = review.Location{}
	badRange := validFinding()
	badRange.Location.EndLine = 1
	badSeverity := validFinding()
	badSeverity.Severity = review.Severity("bogus")
	badDescription := validFinding()
	badDescription.Description = "  "

	cases := []struct {
		name          string
		result        review.ExecutionResult
		wantMalformed bool
	}{
		{
			name: "missing verdict",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Summary: "no verdict",
			},
			wantMalformed: true,
		},
		{
			name: "invalid verdict",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.Verdict("maybe"), Summary: "bad verdict",
			},
			wantMalformed: true,
		},
		{
			name: "invalid location",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictComment, Findings: []review.Finding{findingWithPath},
			},
			wantMalformed: true,
		},
		{
			name: "invalid line range",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictComment, Findings: []review.Finding{badRange},
			},
			wantMalformed: true,
		},
		{
			name: "invalid severity",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictComment, Findings: []review.Finding{badSeverity},
			},
			wantMalformed: true,
		},
		{
			name: "blank description",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictComment, Findings: []review.Finding{badDescription},
			},
			wantMalformed: true,
		},
		{
			name: "no content",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictPass,
			},
		},
		{
			name: "whitespace content",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
				Verdict: review.VerdictPass, Summary: "  ", Markdown: " \n", Limitations: []string{" \t"},
			},
		},
		{
			name: "unsupported format",
			result: review.ExecutionResult{
				Status: review.StatusCompleted, ResponseFormat: review.ResponseFormat("json"),
				Verdict: review.VerdictPass, Summary: "unknown format",
			},
			wantMalformed: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NormalizeExecutionResult(tc.result, ParseOptions{})
			if err == nil {
				t.Fatalf("NormalizeExecutionResult succeeded with %+v", result)
			}
			if review.ErrorClassOf(err) != review.ClassIncomplete {
				t.Fatalf("error class = %q, want incomplete", review.ErrorClassOf(err))
			}
			if tc.wantMalformed && !errors.Is(err, ErrMalformedResponse) {
				t.Fatalf("error = %v, want ErrMalformedResponse", err)
			}
		})
	}
}

func TestNormalizeExecutionResultRawConflictingVerdictsNeverApprove(t *testing.T) {
	conflicting := "## Review\n\nReview verdict: APPROVE\n\n```minao-review\n" +
		`{"verdict":"REQUEST_CHANGES","summary":"Structured body."}` + "\n```\n"
	var diagnostics bytes.Buffer
	result, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictPass,
		Markdown: conflicting,
	}, ParseOptions{Diagnostics: &diagnostics})
	if err != nil {
		t.Fatalf("NormalizeExecutionResult: %v", err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Fatal("raw Markdown was not regenerated canonically")
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") {
		t.Fatalf("canonical Markdown retained conflicting approval: %q", result.Markdown)
	}
	if !containsString(result.Limitations, conflictWarning) {
		t.Fatalf("limitations = %v, want %q", result.Limitations, conflictWarning)
	}
	if diagnostics.Len() == 0 {
		t.Fatal("expected conflicting verdict diagnostic")
	}

	duplicate, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:   review.StatusCompleted,
		Markdown: "Review verdict: APPROVE\nReview verdict: REQUEST_CHANGES\n",
	}, ParseOptions{})
	if err != nil {
		t.Fatalf("duplicate NormalizeExecutionResult: %v", err)
	}
	if duplicate.Verdict != review.VerdictComment || !containsString(duplicate.Limitations, verdictWarning) {
		t.Fatalf("duplicate result = %+v", duplicate)
	}
}

func TestNormalizeExecutionResultRawMergesBackendMetadata(t *testing.T) {
	result, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:      review.StatusCompleted,
		Summary:     "Fallback summary",
		Findings:    []review.Finding{validFinding()},
		Limitations: []string{"extra limitation"},
		Markdown:    "Review verdict: COMMENT\n",
	}, ParseOptions{})
	if err != nil {
		t.Fatalf("NormalizeExecutionResult: %v", err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q", result.Verdict)
	}
	if result.Summary != "Fallback summary" {
		t.Fatalf("summary = %q", result.Summary)
	}
	if len(result.Findings) != 1 {
		t.Fatalf("findings = %+v", result.Findings)
	}
	if !containsString(result.Limitations, "extra limitation") {
		t.Fatalf("limitations = %v", result.Limitations)
	}
	if result.Markdown != CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations) {
		t.Fatalf("markdown = %q", result.Markdown)
	}
}

func TestNormalizeExecutionResultNonCompletedPassesThrough(t *testing.T) {
	input := review.ExecutionResult{
		Status:         review.StatusFailed,
		ResponseFormat: review.ResponseFormatStructured,
		Reason:         "quota exceeded",
	}
	result, err := NormalizeExecutionResult(input, ParseOptions{})
	if err != nil {
		t.Fatalf("NormalizeExecutionResult: %v", err)
	}
	if result.Status != review.StatusFailed || result.Reason != "quota exceeded" {
		t.Fatalf("result = %+v", result)
	}
}

func TestNormalizeExecutionResultPassWithUnresolvedPreviousFindingsDowngrades(t *testing.T) {
	result, err := NormalizeExecutionResult(review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictPass,
		Summary:        "Looks fine.",
		PreviousFindings: []review.PreviousFinding{{
			Severity:    review.SeverityHigh,
			Location:    review.Location{Path: "old/widget.go", StartLine: 10},
			Description: "Old issue.",
			Status:      review.PreviousFindingNotAddressed,
		}},
	}, ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != review.VerdictComment {
		t.Fatalf("verdict = %q, want comment", result.Verdict)
	}
	if !containsString(result.Limitations, previousUnresolvedWarning) {
		t.Fatalf("limitations = %v", result.Limitations)
	}
	if strings.Contains(result.Markdown, "Review verdict: APPROVE") || !strings.Contains(result.Markdown, "## Previous Findings") {
		t.Fatalf("unsafe canonical Markdown: %q", result.Markdown)
	}
}
