package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func policyContext() review.ReviewContext {
	return review.ReviewContext{
		Text: []review.LabeledText{{
			Label: "internal/widget/widget.go",
			Text:  "one\ntwo\nthree\n",
		}},
	}
}

func runPolicyBackend(t *testing.T, material review.ReviewContext, result review.ExecutionResult, profile *provider.ResolvedProfile) (review.ReviewResult, error) {
	t.Helper()
	backend := &fakeBackend{
		id: "opencode",
		execute: func(context.Context, review.ExecutionRequest, review.Observer) (review.ExecutionResult, error) {
			return result, nil
		},
	}
	engine := mustEngine(t, Options{
		Registry:  mustDefaultRegistry(t),
		Discovery: okDiscovery(t),
		Source:    &fakeSource{context: material},
		Backends:  map[string]review.Backend{"deepseek": backend},
		Profile:   profile,
	})
	outcome, err := engine.Run(context.Background(), sampleRequest(), RunOptions{
		ExplicitProvider: "deepseek",
		ExplicitModel:    "deepseek/deepseek-flash",
	}, nil)
	return outcome.Result, err
}

func TestTrustedSeverityGateEscalatesAndPolicyOverrides(t *testing.T) {
	highFinding := review.Finding{
		Severity:    review.SeverityHigh,
		Location:    review.Location{Path: "internal/widget/widget.go", StartLine: 1, EndLine: 2},
		Description: "Widget is closed twice.",
	}
	t.Run("default high blocks", func(t *testing.T) {
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "One issue.",
			Findings:       []review.Finding{highFinding},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictChangesRequested || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
		if !containsText(result.Limitations, "trusted severity gate") {
			t.Fatalf("missing severity gate limitation: %v", result.Limitations)
		}
		wantMarkdown := output.CanonicalMarkdown(result.Verdict, result.Summary, result.Findings, result.Limitations)
		if result.Markdown != wantMarkdown || !strings.Contains(result.Markdown, "Review verdict: REQUEST_CHANGES") {
			t.Fatalf("Markdown is not canonical: %q", result.Markdown)
		}
	})
	t.Run("approval with high finding limitation cannot pass", func(t *testing.T) {
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks fine.",
			Findings:       []review.Finding{highFinding},
			Limitations:    []string{"Binary asset skipped."},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictChangesRequested || result.Approved() || len(result.Findings) != 1 {
			t.Fatalf("result = %+v", result)
		}
		if !containsText(result.Limitations, "Binary asset skipped.") ||
			!containsText(result.Limitations, "trusted severity gate") {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})
	t.Run("profile threshold critical keeps high finding as comment", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			BlockingSeverity: "critical",
		})
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "One high issue.",
			Findings:       []review.Finding{highFinding},
		}, &profile)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictComment {
			t.Fatalf("result = %+v", result)
		}
		if containsText(result.Limitations, "trusted severity gate") {
			t.Fatalf("unexpected severity escalation: %v", result.Limitations)
		}
	})
	t.Run("profile threshold medium escalates medium finding", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			BlockingSeverity: "medium",
		})
		medium := highFinding
		medium.Severity = review.SeverityMedium
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "One medium issue.",
			Findings:       []review.Finding{medium},
		}, &profile)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictChangesRequested {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("profile none disables escalation", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			BlockingSeverity: "none",
		})
		critical := highFinding
		critical.Severity = review.SeverityCritical
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "One critical issue.",
			Findings:       []review.Finding{critical},
		}, &profile)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictComment {
			t.Fatalf("result = %+v", result)
		}
	})
}

func TestIncompleteReviewGateAndLegacyProsePolicy(t *testing.T) {
	t.Run("default limitations downgrade pass", func(t *testing.T) {
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Partial.",
			Limitations:    []string{"Skipped binary fixture."},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictComment || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("trusted fail gate fails incomplete review", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			IncompleteReview: "fail",
		})
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Partial.",
			Limitations:    []string{"Skipped binary fixture."},
		}, &profile)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if result.Status != review.StatusFailed || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("fail gate ignores pass-downgrade warning when findings exist", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			IncompleteReview: "fail",
		})
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "One issue.",
			Findings: []review.Finding{{
				Severity:    review.SeverityHigh,
				Location:    review.Location{Path: "internal/widget/widget.go", StartLine: 1},
				Description: "Widget is closed twice.",
			}},
		}, &profile)
		if err != nil {
			t.Fatalf("findings-only review should not fail the incomplete gate: %v", err)
		}
		if result.Verdict != review.VerdictChangesRequested || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("legacy prose high finding limitation approve cannot pass", func(t *testing.T) {
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:  review.StatusCompleted,
			Verdict: review.VerdictComment,
			Markdown: "## Summary\n\n[HIGH] internal/widget/widget.go:1 Widget is closed twice.\n" +
				"Skipped binary fixture.\n\nReview verdict: APPROVE\n",
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictComment || result.Approved() || result.Status != review.StatusCompleted {
			t.Fatalf("result = %+v", result)
		}
		if strings.Contains(result.Markdown, "Review verdict: APPROVE") {
			t.Fatalf("canonical Markdown retained approval: %q", result.Markdown)
		}
	})
}

func TestEngineRejectsLocationsOutsideMaterialScope(t *testing.T) {
	finding := review.Finding{
		Severity:    review.SeverityMedium,
		Location:    review.Location{Path: "internal/widget/widget.go", StartLine: 1, EndLine: 2},
		Description: "Valid location.",
	}
	valid := review.ExecutionResult{
		Status:         review.StatusCompleted,
		ResponseFormat: review.ResponseFormatStructured,
		Verdict:        review.VerdictComment,
		Summary:        "One issue.",
		Findings:       []review.Finding{finding},
	}
	result, err := runPolicyBackend(t, policyContext(), valid, nil)
	if err != nil || result.Verdict != review.VerdictComment {
		t.Fatalf("valid location result=%+v err=%v", result, err)
	}

	cases := []review.Location{
		{Path: "invented.go", StartLine: 1},
		{Path: "internal/widget/widget.go", StartLine: 1, EndLine: 99},
	}
	for _, location := range cases {
		bad := valid
		bad.Findings = []review.Finding{finding}
		bad.Findings[0].Location = location
		result, err := runPolicyBackend(t, policyContext(), bad, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Errorf("location %+v: err=%v class=%s", location, err, review.ErrorClassOf(err))
		}
		if !errors.Is(err, output.ErrMalformedResponse) || result.Status != review.StatusFailed || result.Approved() {
			t.Errorf("location %+v: result=%+v err=%v", location, result, err)
		}
	}
}

func previousPolicyContext() review.ReviewContext {
	material := policyContext()
	material.Text = append(material.Text, review.LabeledText{
		Label: "pr:previous-review",
		Text: "Last reviewed commit: abcdef\n- **[HIGH]** `old/widget.go:10-12` — Widget closed twice.\n" +
			"Review verdict: REQUEST_CHANGES\n",
	})
	return material
}

func TestStructuredPreviousFindingsPolicyAndLegacyProseGate(t *testing.T) {
	previousBase := review.PreviousFinding{
		Severity:    review.SeverityHigh,
		Location:    review.Location{Path: "old/widget.go", StartLine: 10, EndLine: 12},
		Description: "Widget closed twice.",
		Status:      review.PreviousFindingNotAddressed,
		Evidence:    "Still double closed.",
	}
	t.Run("unresolved high previous finding blocks and escalates", func(t *testing.T) {
		result, err := runPolicyBackend(t, previousPolicyContext(), review.ExecutionResult{
			Status:           review.StatusCompleted,
			ResponseFormat:   review.ResponseFormatStructured,
			Verdict:          review.VerdictPass,
			Summary:          "Everything else is fine.",
			PreviousFindings: []review.PreviousFinding{previousBase},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictChangesRequested || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
		if len(result.PreviousFindings) != 1 || result.PreviousFindings[0].Status != review.PreviousFindingNotAddressed {
			t.Fatalf("previous findings = %+v", result.PreviousFindings)
		}
		if !containsText(result.Limitations, "previous findings remain unresolved") ||
			!containsText(result.Limitations, "unresolved previous finding") {
			t.Fatalf("limitations = %v", result.Limitations)
		}
		if !strings.Contains(result.Markdown, "## Previous Findings") ||
			!strings.Contains(result.Markdown, "**Status:** Not addressed") {
			t.Fatalf("Markdown missing previous findings: %q", result.Markdown)
		}
	})
	t.Run("unresolved medium previous finding blocks approval without escalation", func(t *testing.T) {
		previous := previousBase
		previous.Severity = review.SeverityMedium
		result, err := runPolicyBackend(t, previousPolicyContext(), review.ExecutionResult{
			Status:           review.StatusCompleted,
			ResponseFormat:   review.ResponseFormatStructured,
			Verdict:          review.VerdictPass,
			Summary:          "Unclear prior item.",
			PreviousFindings: []review.PreviousFinding{previous},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictComment || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
		if !containsText(result.Limitations, "previous findings remain unresolved") {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})
	t.Run("addressed previous finding allows clean pass", func(t *testing.T) {
		previous := previousBase
		previous.Status = review.PreviousFindingAddressed
		result, err := runPolicyBackend(t, previousPolicyContext(), review.ExecutionResult{
			Status:           review.StatusCompleted,
			ResponseFormat:   review.ResponseFormatStructured,
			Verdict:          review.VerdictPass,
			Summary:          "Prior issue fixed.",
			PreviousFindings: []review.PreviousFinding{previous},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Verdict != review.VerdictPass || !result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("fail gate allows unresolved previous findings with non-approval verdict", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			IncompleteReview: "fail",
		})
		result, err := runPolicyBackend(t, previousPolicyContext(), review.ExecutionResult{
			Status:           review.StatusCompleted,
			ResponseFormat:   review.ResponseFormatStructured,
			Verdict:          review.VerdictPass,
			Summary:          "Everything else is fine.",
			PreviousFindings: []review.PreviousFinding{previousBase},
		}, &profile)
		if err != nil {
			t.Fatalf("unresolved previous findings should not fail the incomplete gate: %v", err)
		}
		if result.Status != review.StatusCompleted || result.Verdict != review.VerdictChangesRequested || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("fail gate rejects legacy prose response of any verdict", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			IncompleteReview: "fail",
		})
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Summary\n\nLooks fine.\n\nReview verdict: COMMENT\n",
		}, &profile)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v class=%s", err, review.ErrorClassOf(err))
		}
		if result.Status != review.StatusFailed || result.Approved() {
			t.Fatalf("result = %+v", result)
		}
	})
	t.Run("legacy prose preserves summary and warning on default gate", func(t *testing.T) {
		result, err := runPolicyBackend(t, policyContext(), review.ExecutionResult{
			Status:   review.StatusCompleted,
			Verdict:  review.VerdictComment,
			Markdown: "## Summary\n\nLooks fine with caveats.\n\nReview verdict: COMMENT\n",
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != review.StatusCompleted || result.Approved() || !strings.Contains(result.Summary, "Looks fine with caveats.") {
			t.Fatalf("result = %+v", result)
		}
		if !containsText(result.Limitations, "Legacy Markdown review response lacks a validated structured") {
			t.Fatalf("limitations = %v", result.Limitations)
		}
	})
}

func TestPreviousFindingExpandedInIncrementalDiff(t *testing.T) {
	material := review.ReviewContext{Text: []review.LabeledText{
		{Label: "pr:previous-review", Text: "- **[LOW]** `docs/evaluation.md:46-48` — Incorrect binary."},
		{Label: "git:changed-files", Text: "docs/evaluation.md"},
		{Label: "git:diff", Text: `diff --git a/docs/evaluation.md b/docs/evaluation.md
--- a/docs/evaluation.md
+++ b/docs/evaluation.md
@@ -44,8 +44,9 @@
   expect pass with no findings.
 Context
 A corpus is a cases.json file plus its fixture files. Fixtures and labels
-are inputs and ground truth, not report files, and they are embedded in the
-minao binary rather than downloaded at runtime.
+are inputs and ground truth, not report files, and they are embedded in
+internal/eval and compiled into the maintainer-only minao-eval tool rather
+than downloaded at runtime.
 Context
 The evaluation tool uses the embedded corpus.
 A custom directory can be supplied.`},
	}}
	previous := review.PreviousFinding{
		Severity:    review.SeverityLow,
		Location:    review.Location{Path: "docs/evaluation.md", StartLine: 46, EndLine: 49},
		Description: "Incorrect binary.",
		Status:      review.PreviousFindingAddressed,
		Evidence:    "Lines 46-49 now name minao-eval.",
	}
	response := review.ExecutionResult{
		Status: review.StatusCompleted, ResponseFormat: review.ResponseFormatStructured,
		Verdict: review.VerdictPass, Summary: "Documentation corrected.",
		PreviousFindings: []review.PreviousFinding{previous},
	}
	result, err := runPolicyBackend(t, material, response, nil)
	if err != nil {
		t.Fatal(err)
	}
	previous.Location.EndLine = 48
	if !result.Approved() || len(result.PreviousFindings) != 1 || result.PreviousFindings[0] != previous ||
		!strings.Contains(result.Markdown, "docs/evaluation.md:46-48") {
		t.Fatalf("expected original location and current evidence, got %+v", result)
	}
	for _, loc := range []review.Location{
		{Path: "docs/evaluation.md", StartLine: 47, EndLine: 49},
		{Path: "docs/evaluation.md", StartLine: 46, EndLine: 50},
	} {
		response.PreviousFindings[0].Location = loc
		if _, err := runPolicyBackend(t, material, response, nil); review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Errorf("location %v: expected incomplete review, got %v", loc, err)
		}
	}
	response.PreviousFindings[0].Location = review.Location{Path: "docs/evaluation.md", StartLine: 46, EndLine: 49}
	material.Text[0].Text += "\n- **[LOW]** `docs/evaluation.md:46-47` — Another issue."
	if _, err := runPolicyBackend(t, material, response, nil); review.ErrorClassOf(err) != review.ClassIncomplete {
		t.Fatalf("ambiguous prior ranges: expected incomplete review, got %v", err)
	}
}
