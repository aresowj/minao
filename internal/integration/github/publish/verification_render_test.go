package publish

import (
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/review"
)

func TestRenderReviewMarkdownIncludesVerifiedFindingDetails(t *testing.T) {
	result := review.ReviewResult{
		Status:  review.StatusCompleted,
		Verdict: review.VerdictChangesRequested,
		Summary: "One verified issue.",
		Findings: []review.Finding{{
			Severity:           review.SeverityHigh,
			Location:           review.Location{Path: "a.go", StartLine: 2, EndLine: 2},
			Description:        "nil map write",
			Recommendation:     "legacy recommendation",
			Evidence:           "pinned diff reaches the unchecked write",
			Impact:             "handler panics",
			Confidence:         review.ConfidenceHigh,
			Remediation:        "guard the nil map",
			VerificationStatus: review.VerificationStatusVerified,
		}},
		Markdown: "legacy raw markdown must not hide verified details",
	}
	rendered := renderReviewMarkdown(result)
	for _, want := range []string{
		"One verified issue.", "Evidence: pinned diff reaches the unchecked write",
		"Impact: handler panics", "Confidence: high", "Remediation: guard the nil map",
		"Verification: verified",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered verification markdown missing %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "legacy raw markdown") || strings.Contains(rendered, "legacy recommendation") {
		t.Fatalf("rendered markdown included stale content:\n%s", rendered)
	}
	legacy := review.ReviewResult{
		Status:   review.StatusCompleted,
		Verdict:  review.VerdictChangesRequested,
		Findings: []review.Finding{{Severity: review.SeverityHigh, Location: review.Location{Path: "a.go"}, Description: "legacy finding"}},
		Markdown: "legacy raw markdown preserved",
	}
	if got := renderReviewMarkdown(legacy); got != legacy.Markdown {
		t.Fatalf("legacy markdown changed: %q", got)
	}
}
