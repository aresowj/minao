package engine

import (
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func TestSkippedResultUsesCentralSeverityPolicyAndCanonicalMarkdown(t *testing.T) {
	high := review.Finding{
		Severity:    review.SeverityHigh,
		Location:    review.Location{Path: "src/a.go", StartLine: 1},
		Description: "Missing timeout.",
	}
	medium := high
	medium.Severity = review.SeverityMedium

	cases := []struct {
		name     string
		profile  *provider.ResolvedProfile
		findings []review.Finding
		blocking bool
		verdict  review.Verdict
	}{
		{name: "default high blocks high", profile: nil, findings: []review.Finding{high}, blocking: true, verdict: review.VerdictChangesRequested},
		{name: "default high does not block medium", profile: nil, findings: []review.Finding{medium}, blocking: false, verdict: review.VerdictComment},
		{name: "critical override keeps high non-blocking", profile: &provider.ResolvedProfile{BlockingSeverity: "critical"}, findings: []review.Finding{high}, blocking: false, verdict: review.VerdictComment},
		{name: "medium override blocks medium", profile: &provider.ResolvedProfile{BlockingSeverity: "medium"}, findings: []review.Finding{medium}, blocking: true, verdict: review.VerdictChangesRequested},
		{name: "none disables blocking", profile: &provider.ResolvedProfile{BlockingSeverity: "none"}, findings: []review.Finding{high}, blocking: false, verdict: review.VerdictComment},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, blocking := SkippedResult(tc.profile, tc.findings, "No local changes.", []string{"Review skipped."})
			if blocking != tc.blocking {
				t.Fatalf("blocking = %v, want %v", blocking, tc.blocking)
			}
			if result.Status != review.StatusSkipped || len(result.Findings) != len(tc.findings) {
				t.Fatalf("result = %+v", result)
			}
			if err := result.Validate(); err != nil {
				t.Fatalf("skipped result invalid: %v", err)
			}
			want := output.CanonicalReviewMarkdown(tc.verdict, result.Summary, result.Findings, nil, result.Limitations)
			if result.Markdown != want {
				t.Fatalf("Markdown is not canonical:\n got: %q\nwant: %q", result.Markdown, want)
			}
			if !containsText(result.Limitations, "Review skipped.") {
				t.Fatalf("limitations = %v", result.Limitations)
			}
		})
	}
}

func TestRefinalizeResultDowngradesPassAfterAddedLimitation(t *testing.T) {
	original := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictPass,
		Summary:  "Clean review.",
		Attempts: []review.Attempt{{Status: review.StatusCompleted, Verdict: review.VerdictPass}},
	}.Normalize()
	original.Markdown = output.CanonicalReviewMarkdown(original.Verdict, original.Summary, original.Findings, original.PreviousFindings, original.Limitations)
	original.Limitations = append(original.Limitations, "Finding state could not be saved: disk full")
	refined, err := RefinalizeResult(nil, original)
	if err != nil {
		t.Fatal(err)
	}
	if refined.Verdict != review.VerdictComment {
		t.Fatalf("refined verdict = %q, want comment", refined.Verdict)
	}
	if !containsText(refined.Limitations, "approval withheld because findings or limitations were reported") {
		t.Fatalf("limitations = %v", refined.Limitations)
	}
	want := output.CanonicalReviewMarkdown(refined.Verdict, refined.Summary, refined.Findings, refined.PreviousFindings, refined.Limitations)
	if refined.Markdown != want || !strings.Contains(refined.Markdown, "Review verdict: COMMENT") {
		t.Fatalf("refined Markdown is inconsistent: %q", refined.Markdown)
	}
	if err := refined.Validate(); err != nil {
		t.Fatalf("refined result invalid: %v", err)
	}
}
