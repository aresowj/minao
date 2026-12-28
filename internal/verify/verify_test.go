package verify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aresowj/minao/internal/output"
	"github.com/aresowj/minao/internal/review"
)

func testFinding(severity review.Severity, line int, description string) review.Finding {
	return review.Finding{
		Severity:       severity,
		Location:       review.Location{Path: "internal/widget/widget.go", StartLine: line, EndLine: line},
		Description:    description,
		Recommendation: "add a guard",
	}
}

func TestSelectTargetsIsSignificantAndBounded(t *testing.T) {
	findings := []review.Finding{
		testFinding(review.SeverityLow, 1, "low"),
		testFinding(review.SeverityCritical, 2, "critical"),
		testFinding(review.SeverityMedium, 3, "medium"),
		testFinding(review.SeverityHigh, 4, "high"),
	}
	for i := 0; i < MaxCandidates; i++ {
		findings = append(findings, testFinding(review.SeverityHigh, 10+i, "extra"))
	}
	targets, overflow := SelectTargets(findings)
	if len(targets) != MaxCandidates || len(overflow) != 3 {
		t.Fatalf("targets=%d overflow=%d, want %d/3", len(targets), len(overflow), MaxCandidates)
	}
	if targets[0] != 1 || targets[1] != 2 || targets[2] != 3 {
		t.Fatalf("targets = %v, want significant indices first", targets)
	}
}

func TestCandidatesJSONUsesStableNumbersAndFields(t *testing.T) {
	findings := []review.Finding{testFinding(review.SeverityHigh, 7, "nil map write")}
	raw, err := CandidatesJSON(findings, []int{0})
	if err != nil {
		t.Fatalf("CandidatesJSON: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("candidate JSON: %v", err)
	}
	if len(decoded) != 1 || decoded[0]["candidate"] != float64(1) ||
		decoded[0]["description"] != "nil map write" {
		t.Fatalf("decoded candidates = %+v", decoded)
	}
}

func TestReconcileRefutesOnlyExplicitCandidateWithCounterevidence(t *testing.T) {
	findings := []review.Finding{
		testFinding(review.SeverityLow, 1, "low stays"),
		testFinding(review.SeverityHigh, 2, "refuted high"),
		testFinding(review.SeverityMedium, 3, "kept medium"),
	}
	targets := []int{1, 2}
	response := review.ExecutionResult{
		Status:      review.StatusCompleted,
		Limitations: []string{output.DowngradeWarning, RefutationPrefix + "1: test covers the nil case"},
		Findings:    []review.Finding{findings[2]},
	}
	got, refuted, err := Reconcile(findings, targets, response)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if refuted != 1 || len(got) != 2 || got[0].Description != "low stays" || got[1].Description != "kept medium" {
		t.Fatalf("got=%+v refuted=%d", got, refuted)
	}
}

func TestReconcileFailsClosedOnIncompleteOrAmbiguousOutput(t *testing.T) {
	findings := []review.Finding{
		testFinding(review.SeverityHigh, 2, "first"),
		testFinding(review.SeverityHigh, 3, "second"),
	}
	targets := []int{0, 1}
	cases := map[string]review.ExecutionResult{
		"missing decision": {
			Status:   review.StatusCompleted,
			Findings: []review.Finding{findings[0]},
		},
		"missing counterevidence": {
			Status:      review.StatusCompleted,
			Findings:    []review.Finding{findings[0]},
			Limitations: []string{RefutationPrefix + "2:"},
		},
		"unexpected limitation": {
			Status:      review.StatusCompleted,
			Findings:    findings,
			Limitations: []string{"could not inspect a file"},
		},
		"added finding": {
			Status:   review.StatusCompleted,
			Findings: []review.Finding{findings[0], findings[1], testFinding(review.SeverityHigh, 9, "new")},
		},
		"changed candidate": {
			Status:   review.StatusCompleted,
			Findings: []review.Finding{findings[0], testFinding(review.SeverityHigh, 3, "rewritten")},
		},
		"duplicate refutation": {
			Status:   review.StatusCompleted,
			Findings: findings,
			Limitations: []string{
				RefutationPrefix + "1: a",
				RefutationPrefix + "1: b",
			},
		},
		"previous findings": {
			Status:           review.StatusCompleted,
			Findings:         findings,
			PreviousFindings: []review.PreviousFinding{{}},
		},
		"incomplete status": {Status: review.StatusFailed},
	}
	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Reconcile(findings, targets, response); err == nil {
				t.Fatal("Reconcile succeeded, want fail-closed error")
			}
		})
	}
}

func TestReconcileAllowsAllCandidatesRefuted(t *testing.T) {
	findings := []review.Finding{testFinding(review.SeverityHigh, 2, "refuted")}
	response := review.ExecutionResult{
		Status:      review.StatusCompleted,
		Limitations: []string{strings.TrimSpace(RefutationPrefix + "1: contradicting test")},
	}
	got, refuted, err := Reconcile(findings, []int{0}, response)
	if err != nil || refuted != 1 || len(got) != 0 {
		t.Fatalf("got=%+v refuted=%d err=%v", got, refuted, err)
	}
}
