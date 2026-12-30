package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/input/material"
	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/provider"
	"github.com/aresowj/minao/internal/review"
)

func collectPrivacyFilteredMaterial(t *testing.T) (review.ReviewContext, string) {
	t.Helper()
	const secret = "synthetic-engine-privacy-secret-654"
	root := t.TempDir()
	notesPath := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(notesPath, []byte(
		"before\n"+
			"-----BEGIN PGP PRIVATE KEY BLOCK-----\n"+
			secret+"\n"+
			"-----END PGP PRIVATE KEY BLOCK-----\n"+
			"after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(root, ".env.local")
	if err := os.WriteFile(envPath, []byte("API_KEY="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	collector := material.New(material.Options{
		Inputs: []string{notesPath, envPath},
		Limits: material.DefaultLimits(),
	})
	collected, err := collector.Collect(context.Background(), sampleRequest())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, block := range collected.Text {
		if strings.Contains(block.Text, secret) {
			t.Fatalf("collected block %q leaked secret: %q", block.Label, block.Text)
		}
	}
	limitations := strings.Join(collected.Limitations, "\n")
	if strings.Contains(limitations, secret) ||
		!strings.Contains(limitations, "redacted sensitive content in") ||
		!strings.Contains(limitations, `skipped secret file "`) {
		t.Fatalf("limitations = %q", limitations)
	}
	return collected, secret
}

func runPrivacyPolicyEngine(t *testing.T, material review.ReviewContext, result review.ExecutionResult, profile *provider.ResolvedProfile) (*fakeBackend, RunOutcome, error) {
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
	return backend, outcome, err
}

func TestPrivacyFilteredMaterialFlowsThroughStructuredValidationAndVerdict(t *testing.T) {
	filtered, secret := collectPrivacyFilteredMaterial(t)

	t.Run("clean structured pass is withheld by privacy limitations", func(t *testing.T) {
		backend, outcome, err := runPrivacyPolicyEngine(t, filtered, review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks clean.",
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictComment || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
		limitations := strings.Join(outcome.Result.Limitations, "\n")
		for _, want := range []string{
			"redacted sensitive content in",
			`skipped secret file "`,
			"approval withheld because findings or limitations were reported",
		} {
			if !strings.Contains(limitations, want) {
				t.Fatalf("limitations missing %q: %q", want, limitations)
			}
		}
		wantMarkdown := output.CanonicalReviewMarkdown(
			outcome.Result.Verdict, outcome.Result.Summary, outcome.Result.Findings,
			outcome.Result.PreviousFindings, outcome.Result.Limitations)
		if outcome.Result.Markdown != wantMarkdown ||
			strings.Count(outcome.Result.Markdown, "Review verdict:") != 1 ||
			!strings.Contains(outcome.Result.Markdown, "Review verdict: COMMENT") ||
			strings.Contains(outcome.Result.Markdown, secret) {
			t.Fatalf("canonical markdown = %q", outcome.Result.Markdown)
		}
		if len(backend.captured()) != 1 || backend.captured()[0].Context.Limitations == nil {
			t.Fatalf("backend context missing limitations: %+v", backend.captured())
		}
		for _, block := range backend.captured()[0].Context.Text {
			if strings.Contains(block.Text, secret) {
				t.Fatal("provider context leaked secret")
			}
		}
	})

	t.Run("finding location in filtered material validates after redacted block", func(t *testing.T) {
		_, outcome, err := runPrivacyPolicyEngine(t, filtered, review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictComment,
			Summary:        "One low issue.",
			Findings: []review.Finding{{
				Severity:    review.SeverityLow,
				Location:    review.Location{Path: "notes.txt", StartLine: 5, EndLine: 5},
				Description: "The post-block line needs review.",
			}},
		}, nil)
		if err != nil {
			t.Fatalf("Run filtered location: %v", err)
		}
		if outcome.Result.Status != review.StatusCompleted || outcome.Result.Verdict != review.VerdictComment ||
			len(outcome.Result.Findings) != 1 || outcome.Result.Findings[0].Location.StartLine != 5 {
			t.Fatalf("result = %+v", outcome.Result)
		}
		if !strings.Contains(outcome.Result.Markdown, "notes.txt:5") {
			t.Fatalf("markdown missing validated location: %q", outcome.Result.Markdown)
		}
	})

	t.Run("finding on withheld secret path fails closed", func(t *testing.T) {
		_, outcome, err := runPrivacyPolicyEngine(t, filtered, review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictChangesRequested,
			Summary:        "Claims a finding in withheld file.",
			Findings: []review.Finding{{
				Severity:    review.SeverityHigh,
				Location:    review.Location{Path: ".env.local", StartLine: 1},
				Description: "Should never resolve.",
			}},
		}, nil)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete || !errors.Is(err, output.ErrMalformedResponse) {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
		if strings.Contains(strings.Join(outcome.Result.Limitations, "\n"), secret) {
			t.Fatalf("failed result leaked secret: %v", outcome.Result.Limitations)
		}
	})

	t.Run("trusted incompleteReview fail rejects privacy limitations", func(t *testing.T) {
		reg := mustDefaultRegistry(t)
		profile := resolvedTestProfile(t, reg, provider.ReviewProfile{
			Provider:         "deepseek",
			Model:            "deepseek/deepseek-flash",
			IncompleteReview: "fail",
		})
		_, outcome, err := runPrivacyPolicyEngine(t, filtered, review.ExecutionResult{
			Status:         review.StatusCompleted,
			ResponseFormat: review.ResponseFormatStructured,
			Verdict:        review.VerdictPass,
			Summary:        "Looks clean.",
		}, &profile)
		if err == nil || review.ErrorClassOf(err) != review.ClassIncomplete {
			t.Fatalf("err = %v (class %s)", err, review.ErrorClassOf(err))
		}
		if outcome.Result.Status != review.StatusFailed || outcome.Result.Approved() {
			t.Fatalf("result = %+v", outcome.Result)
		}
	})
}
