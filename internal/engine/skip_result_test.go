package engine

import (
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
